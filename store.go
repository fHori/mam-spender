package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	spendUpload    = "upload"
	spendWedges    = "wedges"
	spendAlternate = "alternate"
	spendOff       = "off"

	maxActivity = 500
	minInterval = 60 // minutes
)

type Settings struct {
	Enabled         bool   `json:"enabled"`
	DryRun          bool   `json:"dryRun"`
	BuyVIP          bool   `json:"buyVip"`
	Spend           string `json:"spend"`
	Buffer          int    `json:"buffer"`
	IntervalMinutes int    `json:"intervalMinutes"`
}

func defaultSettings() Settings {
	return Settings{Enabled: true, DryRun: true, BuyVIP: true, Spend: spendUpload, Buffer: 5000, IntervalMinutes: 720}
}

func (s Settings) validate() error {
	if !slices.Contains([]string{spendUpload, spendWedges, spendAlternate, spendOff}, s.Spend) {
		return fmt.Errorf("unknown spend mode %q", s.Spend)
	}
	if s.Buffer < 0 || s.Buffer > maxBuffer {
		return fmt.Errorf("points buffer must be between 0 and %d", maxBuffer)
	}
	if s.IntervalMinutes < minInterval || s.IntervalMinutes > 7*24*60 {
		return errors.New("interval must be between 1 hour and 7 days")
	}
	return nil
}

type Activity struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"` // run, vip, upload, wedge, dry, token, error
	Message string    `json:"message"`
	Points  *int      `json:"points,omitempty"` // balance afterwards
	Spent   int       `json:"spent,omitempty"`
	Amount  int       `json:"amount,omitempty"` // GiB or wedges
}

// State is everything kept on disk.
type State struct {
	Settings     Settings   `json:"settings"`
	Token        string     `json:"token"`
	SpareToken   string     `json:"spareToken"` // came with an error reply, see Engine.check
	TokenSavedAt time.Time  `json:"tokenSavedAt"`
	TokenStatus  string     `json:"tokenStatus"` // "", ok, rejected
	NextBuy      string     `json:"nextBuy"`     // alternate mode: upload or wedges
	NextRun      time.Time  `json:"nextRun"`
	LastCheck    time.Time  `json:"lastCheck"`
	HoldUntil    time.Time  `json:"holdUntil"` // MAM asked for a pause until then
	User         *User      `json:"user"`
	Activity     []Activity `json:"activity"` // oldest first
}

type Store struct {
	mu      sync.Mutex
	path    string
	state   State
	saveErr error
}

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	s.state = State{Settings: defaultSettings(), NextBuy: spendWedges}
	raw, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		// Stop on a damaged file. Starting with defaults would overwrite the token.
		if err := json.Unmarshal(raw, &s.state); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
		if err := s.state.Settings.validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", s.path, err)
		}
	}
	// Find an unwritable data folder now, not when the token rotates.
	if err := s.update(func(*State) {}); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) get() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	st.Activity = slices.Clone(st.Activity)
	return st
}

// update changes the state and writes it to disk. If the write fails, the change
// stays in memory and goes out with the next write.
func (s *Store) update(fn func(*State)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.state)
	if n := len(s.state.Activity); n > maxActivity {
		s.state.Activity = slices.Clone(s.state.Activity[n-maxActivity:])
	}
	s.saveErr = s.write()
	return s.saveErr
}

func (s *Store) lastSaveErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveErr
}

func (s *Store) write() error {
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	// CreateTemp makes the file 0600.
	f, err := os.CreateTemp(filepath.Dir(s.path), "state-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}
