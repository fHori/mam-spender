package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	blockPoints  = 25000
	blockGiB     = 50
	maxBlocks    = 3
	wedgePoints  = 50000
	pointsCap    = 99999
	maxBuffer    = pointsCap - wedgePoints
	vipRenewDays = 83

	retryDelay = time.Hour
	// A rejected token rarely recovers, so only look once a day.
	rejectedDelay = 24 * time.Hour
	// Gap between manual runs.
	manualGap = time.Minute
	// Contact MAM at least this often, even when paused, so the session stays in use.
	keepAlive = 24 * time.Hour
)

type Engine struct {
	store  *Store
	client *Client
	run    sync.Mutex      // one run at a time
	settle []time.Duration // waits before each balance check after a purchase
}

func newEngine(store *Store, base string) *Engine {
	e := &Engine{store: store, settle: []time.Duration{2 * time.Second, 10 * time.Second}}
	e.client = newClient(base, func() string { return store.get().Token }, e.gotToken)
	return e
}

// gotToken stores a token MAM handed out. One that came with an error reply may
// not belong to this account, so it is only kept as a spare.
func (e *Engine) gotToken(old, next string, good bool) {
	err := e.store.update(func(st *State) {
		switch {
		case st.Token != old: // a different token was pasted meanwhile
		case good:
			st.Token, st.SpareToken, st.TokenSavedAt = next, "", time.Now()
		default:
			st.SpareToken = next
		}
	})
	if err != nil {
		log.Printf("could not save state: %v", err)
	}
}

func (e *Engine) note(a Activity) {
	a.Time = time.Now()
	log.Print(a.Message)
	if err := e.store.update(func(st *State) { st.Activity = append(st.Activity, a) }); err != nil {
		log.Printf("could not save state: %v", err)
	}
}

// setToken stores a pasted token and checks it. It waits for a run in progress.
func (e *Engine) setToken(ctx context.Context, token string) error {
	e.run.Lock()
	defer e.run.Unlock()
	hold := false
	err := e.store.update(func(st *State) {
		hold = time.Now().Before(st.HoldUntil)
		if st.TokenStatus == "rejected" {
			st.NextRun = time.Time{} // it was pushed back a day
		}
		st.Token, st.SpareToken, st.TokenSavedAt, st.TokenStatus = token, "", time.Now(), ""
	})
	if err != nil || hold {
		return err
	}
	_, err = e.check(ctx)
	return err
}

func (e *Engine) setSettings(set Settings) error {
	if err := set.validate(); err != nil {
		return err
	}
	return e.store.update(func(st *State) {
		if set.Enabled != st.Settings.Enabled || set.IntervalMinutes != st.Settings.IntervalMinutes {
			st.NextRun = time.Now().Add(time.Duration(set.IntervalMinutes) * time.Minute)
		}
		st.Settings = set
	})
}

func (e *Engine) loop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		// A shutdown must not cut off a purchase, so requests do not use ctx.
		e.tick(context.WithoutCancel(ctx), time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *Engine) tick(ctx context.Context, now time.Time) {
	st := e.store.get()
	if st.Token == "" || now.Before(st.HoldUntil) {
		return
	}
	if st.Settings.Enabled && !now.Before(st.NextRun) {
		e.tryRun(ctx)
	} else if now.Sub(st.LastCheck) >= keepAlive && e.run.TryLock() {
		defer e.run.Unlock()
		if _, err := e.check(ctx); err != nil {
			e.note(Activity{Kind: "error", Message: "Check failed: " + err.Error()})
		}
	}
}

// tryRun does one full run. It returns false if one is already going.
func (e *Engine) tryRun(ctx context.Context) bool {
	if !e.run.TryLock() {
		return false
	}
	defer e.run.Unlock()
	e.runLocked(ctx)
	return true
}

// manual is tryRun for the button, with limits so it cannot be hammered.
func (e *Engine) manual(ctx context.Context) error {
	st := e.store.get()
	switch now := time.Now(); {
	case st.Token == "":
		return errors.New("add a token first")
	case now.Before(st.HoldUntil):
		return errors.New("MAM asked to wait until " + st.HoldUntil.Format("Jan 2 15:04"))
	case now.Sub(st.LastCheck) < manualGap:
		return errors.New("MAM was contacted less than a minute ago")
	case !e.tryRun(ctx):
		return errors.New("a run is already in progress")
	}
	return nil
}

func (e *Engine) runLocked(ctx context.Context) {
	set := e.store.get().Settings
	delay := time.Duration(set.IntervalMinutes) * time.Minute
	user, err := e.check(ctx)
	if err != nil {
		e.note(Activity{Kind: "error", Message: "Run failed: " + err.Error()})
		if errors.Is(err, errRejected) {
			delay = max(delay, rejectedDelay)
		} else {
			delay = min(delay, retryDelay)
		}
	} else {
		e.spend(ctx, set, user)
	}
	err = e.store.update(func(st *State) {
		st.NextRun = time.Now().Add(delay)
		if st.NextRun.Before(st.HoldUntil) {
			st.NextRun = st.HoldUntil
		}
	})
	if err != nil {
		log.Printf("could not save state: %v", err)
	}
}

// check loads the account and records whether the token works. If the token is
// rejected and there is a spare, it tries that once.
func (e *Engine) check(ctx context.Context) (User, error) {
	user, err := e.client.user(ctx)
	if st := e.store.get(); errors.Is(err, errRejected) && st.SpareToken != "" {
		e.swapToken(st.SpareToken, st.Token)
		var err2 error
		if user, err2 = e.client.user(ctx); errors.Is(err2, errRejected) {
			e.swapToken(st.Token, "")
		} else {
			err = err2
		}
	}
	saveErr := e.store.update(func(st *State) {
		st.LastCheck = time.Now()
		var wait waitError
		switch {
		case errors.As(err, &wait):
			st.HoldUntil = time.Now().Add(wait.d)
		case err == nil:
			st.TokenStatus, st.User, st.SpareToken = "ok", &user, ""
		case errors.Is(err, errRejected):
			st.TokenStatus = "rejected"
		}
	})
	if saveErr != nil {
		log.Printf("could not save state: %v", saveErr)
	}
	return user, err
}

func (e *Engine) swapToken(token, spare string) {
	err := e.store.update(func(st *State) {
		st.Token, st.SpareToken, st.TokenSavedAt = token, spare, time.Now()
	})
	if err != nil {
		log.Printf("could not save state: %v", err)
	}
}

func (e *Engine) spend(ctx context.Context, set Settings, user User) {
	points := user.Points
	acted := false

	if set.BuyVIP && time.Until(user.VIPUntil) <= vipRenewDays*24*time.Hour {
		acted = true
		if set.DryRun {
			e.note(Activity{Kind: "dry", Message: "Dry run: would renew VIP", Points: &points})
		} else {
			res := e.purchase(ctx, purchase{kind: "vip", label: "VIP renewal", query: url.Values{"spendtype": {"VIP"}, "duration": {"max"}}}, points)
			if !res.known {
				return
			}
			points = res.points
		}
	}

	target := set.Spend
	if target == spendAlternate {
		target = e.store.get().NextBuy
	}
	var p purchase
	idle := "Nothing to buy" // what to log if no purchase is made
	switch target {
	case spendUpload:
		idle = fmt.Sprintf("Saving for upload, buys at %d points", blockPoints+set.Buffer)
		blocks := min(maxBlocks, (points-set.Buffer)/blockPoints)
		if points-set.Buffer >= blockPoints {
			gib := blocks * blockGiB
			p = purchase{kind: "upload", label: fmt.Sprintf("%d GiB upload", gib), cost: blocks * blockPoints, amount: gib,
				query: url.Values{"spendtype": {"upload"}, "amount": {strconv.Itoa(gib)}}}
		}
	case spendWedges:
		idle = fmt.Sprintf("Saving for a wedge, buys at %d points", wedgePoints+set.Buffer)
		if points-set.Buffer >= wedgePoints {
			p = purchase{kind: "wedge", label: "Freeleech wedge", cost: wedgePoints, amount: 1,
				query: url.Values{"spendtype": {"wedges"}, "source": {"points"}}}
		}
	}
	switch {
	case p.kind == "":
		if !acted {
			e.note(Activity{Kind: "run", Message: idle, Points: &points})
		}
	case set.DryRun:
		e.note(Activity{Kind: "dry", Message: "Dry run: would buy " + p.label, Points: &points})
	default:
		res := e.purchase(ctx, p, points)
		if res.bought && set.Spend == spendAlternate {
			next := spendUpload
			if target == spendUpload {
				next = spendWedges
			}
			if err := e.store.update(func(st *State) { st.NextBuy = next }); err != nil {
				log.Printf("could not save state: %v", err)
			}
		}
	}
}

type purchase struct {
	kind, label  string
	cost, amount int // cost 0: not known in advance
	query        url.Values
}

type result struct {
	bought bool
	known  bool // false: stop, the outcome or balance is unclear
	points int
}

// purchase sends one request, never repeats it, and checks the balance afterwards.
func (e *Engine) purchase(ctx context.Context, p purchase, before int) result {
	err := e.client.buy(ctx, p.query)
	var wait waitError
	if errors.As(err, &wait) {
		if err := e.store.update(func(st *State) { st.HoldUntil = time.Now().Add(wait.d) }); err != nil {
			log.Printf("could not save state: %v", err)
		}
		e.note(Activity{Kind: "error", Message: p.label + ": " + wait.Error(), Points: &before})
		return result{}
	}
	var refused refusedError
	if errors.As(err, &refused) {
		e.note(Activity{Kind: "error", Message: p.label + ": " + err.Error(), Points: &before})
		return result{known: true, points: before}
	}

	// Points keep accruing, so half the price is enough to recognise a purchase.
	want := max(1, p.cost/2)
	for _, wait := range e.settle {
		time.Sleep(wait)
		after, checkErr := e.check(ctx)
		var wait waitError
		if errors.As(checkErr, &wait) || errors.Is(checkErr, errRejected) {
			break
		}
		if checkErr == nil && before-after.Points >= want {
			spent := before - after.Points
			e.note(Activity{Kind: p.kind, Message: "Bought " + p.label, Points: &after.Points, Spent: spent, Amount: p.amount})
			return result{bought: true, known: true, points: after.Points}
		}
	}
	if err == nil {
		e.note(Activity{Kind: "error", Message: p.label + ": MAM accepted it, but the points have not dropped"})
		return result{bought: true}
	}
	e.note(Activity{Kind: "error", Message: p.label + ": outcome unclear, " + err.Error()})
	return result{}
}
