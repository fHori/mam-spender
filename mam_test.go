package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	tokenA = "AAAAAAAAAAAAAAAAAAAA"
	tokenB = "BBBBBBBB%2Bbbbbbbb-_"
	tokenC = "CCCCCCCCCCCCCCCCCCCC"
)

// fakeMAM behaves like the site: only the current token works, and setting
// rotateTo hands out a new one with the next good reply.
type fakeMAM struct {
	sync.Mutex
	token, rotateTo string
	points          int
	vip             string
	buys            []string
	buyReply        func(w http.ResponseWriter) bool // true: handled
	ignoreBuys      bool
	setCookie       string // raw header on every reply, even bad ones
	fail            int
	retryAfter      string
	requests        int
	agent           string
	rotateAlways    bool
	serial          int
	failOnce        int // like fail, for one request, and still rotates
}

func (f *fakeMAM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	f.requests++
	f.agent = r.UserAgent()
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	if f.setCookie != "" {
		w.Header().Add("Set-Cookie", f.setCookie)
	}
	if f.fail != 0 {
		w.WriteHeader(f.fail)
		return
	}
	if r.Header.Get("Cookie") != "mam_id="+f.token {
		w.Write([]byte("<html>login</html>"))
		return
	}
	if f.rotateAlways {
		f.serial++
		f.rotateTo = fmt.Sprintf("SERIAL%%2B%020d", f.serial)
	}
	if f.rotateTo != "" {
		f.token, f.rotateTo = f.rotateTo, ""
		http.SetCookie(w, &http.Cookie{Name: "mam_id", Value: f.token, MaxAge: 30 * 86400, Domain: ".myanonamouse.net"})
	}
	if f.failOnce != 0 {
		w.WriteHeader(f.failOnce)
		f.failOnce = 0
		return
	}
	switch r.URL.Path {
	case "/jsonLoad.php":
		json.NewEncoder(w).Encode(map[string]any{"uid": 1, "username": "mouse", "seedbonus": f.points, "ratio": "∞", "wedges": 3, "vip_until": f.vip})
	case "/json/bonusBuy.php/":
		q := r.URL.Query()
		f.buys = append(f.buys, q.Get("spendtype")+q.Get("amount"))
		if !f.ignoreBuys {
			switch q.Get("spendtype") {
			case "upload":
				f.points -= map[string]int{"50": 25000, "100": 50000, "150": 75000}[q.Get("amount")]
			case "wedges":
				f.points -= 50000
			case "VIP":
				f.points -= 5000
				f.vip = vipIn(90)
			}
		}
		if f.buyReply != nil && f.buyReply(w) {
			return
		}
		w.Write([]byte(`{"success":true}`))
	}
}

func vipIn(days int) string {
	return time.Now().UTC().AddDate(0, 0, days).Format(time.DateTime)
}

func setup(t *testing.T, set func(*Settings)) (*fakeMAM, *Engine, string) {
	t.Helper()
	f := &fakeMAM{token: tokenA, points: 90000, vip: vipIn(89)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := newEngine(store, srv.URL)
	e.settle = []time.Duration{0, 0}
	store.update(func(st *State) {
		st.Token = tokenA
		st.Settings.DryRun = false
		if set != nil {
			set(&st.Settings)
		}
	})
	return f, e, dir
}

func (f *fakeMAM) expectBuys(t *testing.T, want ...string) {
	t.Helper()
	if got := strings.Join(f.buys, ","); got != strings.Join(want, ",") {
		t.Errorf("bought %q, want %q", got, want)
	}
}

func TestRotationSurvivesRestart(t *testing.T) {
	f, e, dir := setup(t, nil)
	f.rotateTo = tokenB
	e.tryRun(t.Context()) // rotates on the first request, buys with the new token
	f.expectBuys(t, "upload150")

	store, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.get().Token; got != tokenB {
		t.Fatalf("token on disk %q, want %q", got, tokenB)
	}
	if _, err := newEngine(store, e.client.base).check(t.Context()); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(dir, "state.json"))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state.json mode %v", info.Mode())
	}
}

func TestRotationOnPurchaseReply(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.buyReply = func(w http.ResponseWriter) bool {
		f.token = tokenC
		http.SetCookie(w, &http.Cookie{Name: "mam_id", Value: tokenC})
		return false
	}
	e.tryRun(t.Context())
	if st := e.store.get(); st.Token != tokenC || st.TokenStatus != "ok" {
		t.Errorf("token %q, status %q", st.Token, st.TokenStatus)
	}
}

func TestBadCookiesIgnored(t *testing.T) {
	for _, c := range []string{
		"mam_id=deleted; expires=Thu, 01 Jan 1970 00:00:01 GMT; Max-Age=0",
		"mam_id=deleted",
		"mam_id=" + tokenC + "; Max-Age=0",
		"mam_id=" + tokenC + "; expires=Thu, 01 Jan 1970 00:00:01 GMT",
		"mam_id=",
		"other=" + tokenC,
	} {
		f, e, _ := setup(t, nil)
		f.setCookie = c
		if _, err := e.check(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := e.store.get().Token; got != tokenA {
			t.Errorf("%q replaced the token with %q", c, got)
		}
	}
}

func TestCookieFromRejectedReplyIgnored(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.token = tokenB // ours is dead
	f.setCookie = "mam_id=" + tokenC
	e.tryRun(t.Context())
	if st := e.store.get(); st.Token != tokenA || st.TokenStatus != "rejected" {
		t.Errorf("token %q, status %q", st.Token, st.TokenStatus)
	}
	f.expectBuys(t)
}

func TestPastedTokenWins(t *testing.T) {
	_, e, _ := setup(t, nil)
	e.store.update(func(st *State) { st.Token = tokenC })
	e.gotToken(tokenA, tokenB, true)
	e.gotToken(tokenA, tokenB, false)
	if e.store.get().SpareToken != "" {
		t.Error("spare kept for a replaced token")
	}
	if got := e.store.get().Token; got != tokenC {
		t.Errorf("token %q", got)
	}
}

func TestKeepAliveWhilePaused(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.Enabled = false })
	e.store.update(func(st *State) { st.LastCheck = time.Now().Add(-25 * time.Hour) })
	f.rotateTo = tokenB
	e.tick(t.Context(), time.Now())
	if got := e.store.get().Token; got != tokenB {
		t.Errorf("token %q", got)
	}
	f.expectBuys(t)
}

func TestSpending(t *testing.T) {
	for name, c := range map[string]struct {
		points int
		vip    string
		set    Settings
		want   []string
	}{
		"upload capped at 150":    {99999, vipIn(89), Settings{Spend: spendUpload}, []string{"upload150"}},
		"exactly one block":       {30000, vipIn(89), Settings{Spend: spendUpload, Buffer: 5000}, []string{"upload50"}},
		"one point short":         {29999, vipIn(89), Settings{Spend: spendUpload, Buffer: 5000}, nil},
		"below the buffer":        {100, vipIn(89), Settings{Spend: spendUpload, Buffer: 5000}, nil},
		"wedge":                   {55000, vipIn(89), Settings{Spend: spendWedges, Buffer: 5000}, []string{"wedges"}},
		"wedge one point short":   {54999, vipIn(89), Settings{Spend: spendWedges, Buffer: 5000}, nil},
		"off":                     {99999, vipIn(89), Settings{Spend: spendOff}, nil},
		"vip then upload":         {60000, vipIn(80), Settings{Spend: spendUpload, BuyVIP: true, Buffer: 5000}, []string{"VIP", "upload100"}},
		"vip not due":             {10000, vipIn(84), Settings{Spend: spendOff, BuyVIP: true}, nil},
		"vip missing":             {10000, "", Settings{Spend: spendOff, BuyVIP: true}, []string{"VIP"}},
		"vip off":                 {10000, vipIn(1), Settings{Spend: spendOff}, nil},
		"dry run buys nothing":    {99999, vipIn(1), Settings{Spend: spendUpload, BuyVIP: true, DryRun: true}, nil},
		"alternate starts wedges": {99999, vipIn(89), Settings{Spend: spendAlternate}, []string{"wedges"}},
	} {
		t.Run(name, func(t *testing.T) {
			c.set.IntervalMinutes = 60
			f, e, _ := setup(t, func(s *Settings) { *s = c.set })
			f.points, f.vip = c.points, c.vip
			e.tryRun(t.Context())
			f.expectBuys(t, c.want...)
		})
	}
}

func TestAlternateFlips(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.Spend = spendAlternate })
	for range 3 {
		f.points = 60000
		e.tryRun(t.Context())
	}
	f.expectBuys(t, "wedges", "upload100", "wedges")
}

// Balances from a real account: 5,000 buffer, alternating, 12 hours apart.
func TestAlternateSavesForTheNextItem(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.Spend, s.Buffer = spendAlternate, 5000 })
	var got []string
	for _, points := range []int{78484, 36950, 20405, 28766, 36982, 45443, 53889, 62346, 20800} {
		f.points = points
		e.tryRun(t.Context())
		act := e.store.get().Activity
		got = append(got, act[len(act)-1].Message)
	}
	wedge, upload := "Saving for a wedge, buys at 55000 points", "Saving for upload, buys at 30000 points"
	want := []string{"Bought Freeleech wedge", "Bought 50 GiB upload", wedge, wedge, wedge, wedge, wedge, "Bought Freeleech wedge", upload}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

func TestRefusedPurchase(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.Spend = spendAlternate })
	f.ignoreBuys = true
	f.buyReply = func(w http.ResponseWriter) bool {
		w.Write([]byte(`{"success":false,"error":"Not today"}`))
		return true
	}
	e.tryRun(t.Context())
	st := e.store.get()
	if st.NextBuy != spendWedges {
		t.Error("alternate moved on after a refusal")
	}
	if msg := st.Activity[len(st.Activity)-1].Message; !strings.Contains(msg, "Not today") {
		t.Errorf("message %q", msg)
	}
}

// The purchase goes through but the connection drops before the reply.
func TestDroppedPurchaseIsNotRepeated(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.buyReply = func(w http.ResponseWriter) bool { panic(http.ErrAbortHandler) }
	e.tryRun(t.Context())
	f.expectBuys(t, "upload150")
	st := e.store.get()
	if a := st.Activity[len(st.Activity)-1]; a.Kind != "upload" || a.Spent != 75000 {
		t.Errorf("activity %+v", a)
	}
}

func TestOutageRetriesSoon(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.fail = 503
	e.tick(t.Context(), time.Now())
	st := e.store.get()
	if d := time.Until(st.NextRun); d < retryDelay-time.Minute || d > retryDelay {
		t.Errorf("next run in %v", d)
	}
	if st.TokenStatus == "rejected" {
		t.Error("an outage marked the token as rejected")
	}
}

func TestRequestCounts(t *testing.T) {
	f, e, _ := setup(t, nil)
	e.tryRun(t.Context())
	if f.requests != 3 { // check, buy, check
		t.Errorf("a run with one purchase made %d requests", f.requests)
	}
	if f.agent != "mam-spend" {
		t.Errorf("user agent %q", f.agent)
	}
	f.requests = 0
	if err := e.manual(t.Context()); err == nil {
		t.Error("second run allowed straight away")
	}
	for i := range 11 * 60 { // the interval is 12h
		e.tick(t.Context(), time.Now().Add(time.Duration(i)*time.Minute))
	}
	if f.requests != 0 {
		t.Errorf("%d requests between runs", f.requests)
	}
}

func TestRejectedTokenWaitsADay(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.IntervalMinutes = 60 })
	f.token = tokenB
	e.tick(t.Context(), time.Now())
	for i := range 23 {
		e.tick(t.Context(), time.Now().Add(time.Duration(i)*time.Hour))
	}
	if f.requests != 1 {
		t.Errorf("%d requests with a dead token", f.requests)
	}
	// A new token gets things going again.
	if err := e.setToken(t.Context(), tokenB); err != nil {
		t.Fatal(err)
	}
	e.tick(t.Context(), time.Now())
	f.expectBuys(t, "upload150")
}

// MAM replaces the token on every reply and the old one dies at once.
func TestRotationOnEveryRequest(t *testing.T) {
	f, e, dir := setup(t, func(s *Settings) { s.Spend, s.BuyVIP = spendAlternate, true })
	f.rotateAlways = true
	for i := range 40 {
		f.points, f.vip = 90000, vipIn(80)
		e.tryRun(t.Context())
		if i%10 == 0 { // restart
			store, err := openStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			settle := e.settle
			e = newEngine(store, e.client.base)
			e.settle = settle
		}
	}
	if len(f.buys) != 80 {
		t.Errorf("%d purchases, want 80", len(f.buys))
	}
	st := e.store.get()
	if st.Token != f.token || st.TokenStatus != "ok" {
		t.Errorf("lost the token, status %q", st.TokenStatus)
	}
	for _, a := range st.Activity {
		if a.Kind == "error" {
			t.Fatalf("error in activity: %s", a.Message)
		}
	}
}

// The new token arrives with an error reply, and the old one is already dead.
func TestTokenFromErrorReply(t *testing.T) {
	for _, code := range []int{500, 502, 403} {
		f, e, _ := setup(t, func(s *Settings) { s.Enabled = false })
		f.rotateTo, f.failOnce = tokenB, code
		e.check(t.Context())
		if _, err := e.check(t.Context()); err != nil {
			t.Errorf("after HTTP %d: %v", code, err)
		}
		if st := e.store.get(); st.Token != tokenB || st.SpareToken != "" && code != 403 {
			t.Errorf("after HTTP %d: token %q, spare %q", code, st.Token, st.SpareToken)
		}
	}
}

// A purchase succeeds, but its reply is not JSON and carries the new token.
func TestTokenFromOddPurchaseReply(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.buyReply = func(w http.ResponseWriter) bool {
		f.token = tokenC
		http.SetCookie(w, &http.Cookie{Name: "mam_id", Value: tokenC})
		w.Write([]byte("<html>ok"))
		return true
	}
	e.tryRun(t.Context())
	f.expectBuys(t, "upload150")
	st := e.store.get()
	if a := st.Activity[len(st.Activity)-1]; st.Token != tokenC || a.Kind != "upload" {
		t.Errorf("token %q, activity %+v", st.Token, a)
	}
}

func TestUselessSpareIsDropped(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.token, f.setCookie = tokenB, "mam_id="+tokenC
	e.check(t.Context())
	if st := e.store.get(); st.Token != tokenA || st.SpareToken != "" || f.requests != 2 {
		t.Errorf("token %q, spare %q, %d requests", st.Token, st.SpareToken, f.requests)
	}
}

func TestBlockedWaitsADay(t *testing.T) {
	f, e, _ := setup(t, nil)
	f.fail = 406
	e.tick(t.Context(), time.Now())
	for i := range 23 {
		e.tick(t.Context(), time.Now().Add(time.Duration(i)*time.Hour))
	}
	if f.requests != 1 {
		t.Errorf("%d requests", f.requests)
	}
}

func TestRetryAfter(t *testing.T) {
	f, e, _ := setup(t, func(s *Settings) { s.IntervalMinutes = 60 })
	f.fail, f.retryAfter = 429, "10800"
	e.tick(t.Context(), time.Now())
	e.store.update(func(st *State) { st.LastCheck = time.Time{} })
	for i := range 170 {
		e.tick(t.Context(), time.Now().Add(time.Duration(i)*time.Minute))
	}
	if err := e.manual(t.Context()); err == nil {
		t.Error("manual run allowed during the wait")
	}
	if err := e.setToken(t.Context(), tokenC); err != nil {
		t.Error(err)
	}
	if f.requests != 1 {
		t.Errorf("%d requests during the wait", f.requests)
	}
	now := time.Now()
	for in, want := range map[string]time.Duration{
		"": time.Hour, "5": time.Hour, "-1": time.Hour, "7200": 2 * time.Hour,
		"99999999999": 7 * 24 * time.Hour,
		now.Add(5 * time.Hour).UTC().Format(http.TimeFormat): 5 * time.Hour,
	} {
		if got := retryAfter(in, now); got.Round(time.Minute) != want {
			t.Errorf("retryAfter(%q) = %v", in, got)
		}
	}
}

func TestDamagedStateIsKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	os.WriteFile(path, []byte(`{"token":"`), 0o600)
	if _, err := openStore(dir); err == nil {
		t.Fatal("damaged file accepted")
	}
	if raw, _ := os.ReadFile(path); string(raw) != `{"token":"` {
		t.Error("damaged file was overwritten")
	}
}

func TestParseToken(t *testing.T) {
	for in, want := range map[string]string{
		" " + tokenA + "\n":             tokenA,
		"mam_id=" + tokenB:              tokenB,
		"Cookie: a=b; mam_id=" + tokenB: tokenB,
		"short":                         "",
		"has spaces in the value":       "",
		tokenA + "\r\nX-Evil: 1":        "",
	} {
		if got, _ := parseToken(in); got != want {
			t.Errorf("parseToken(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPassword(t *testing.T) {
	_, e, _ := setup(t, nil)
	status := func(password, given string) int {
		r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		if given != "" {
			r.SetBasicAuth("anyone", given)
		}
		w := httptest.NewRecorder()
		requirePassword(password, newHandler(e)).ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		password, given string
		want            int
	}{{"", "", 200}, {"pässword", "", 401}, {"pässword", "wrong", 401}, {"pässword", "pässword", 200}} {
		if got := status(c.password, c.given); got != c.want {
			t.Errorf("password %q, given %q: %d, want %d", c.password, c.given, got, c.want)
		}
	}
}

func TestAPI(t *testing.T) {
	f, e, _ := setup(t, nil)
	h := newHandler(e)
	call := func(path, body, origin string) *httptest.ResponseRecorder {
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := call("/api/state", "", ""); w.Code != 200 || strings.Contains(w.Body.String(), tokenA) {
		t.Errorf("state: %d, or it leaks the token", w.Code)
	}
	if w := call("/api/run", "{}", "https://evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("cross-origin run: %d", w.Code)
	}
	if w := call("/api/settings", `{"spend":"upload","buffer":-1,"intervalMinutes":60}`, ""); w.Code != 400 {
		t.Errorf("bad settings: %d", w.Code)
	}
	f.token = tokenC
	if w := call("/api/token", `{"token":"`+tokenC+`"}`, ""); w.Code != 200 || e.store.get().TokenStatus != "ok" {
		t.Errorf("token: %d %s", w.Code, w.Body)
	}
	f.expectBuys(t)
}
