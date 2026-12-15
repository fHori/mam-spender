package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)

//go:embed web/index.html
var web embed.FS

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	store, err := openStore(env("MAM_DATA", "data"))
	if err != nil {
		log.Fatal(err)
	}
	engine := newEngine(store, env("MAM_URL", "https://www.myanonamouse.net"))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              env("MAM_LISTEN", "127.0.0.1:8765"),
		Handler:           requirePassword(os.Getenv("UI_PASSWORD"), newHandler(engine)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("listening on http://%s", srv.Addr)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	engine.loop(ctx)
	srv.Close()
	engine.run.Lock() // let a manual run finish
}

// requirePassword asks the browser for a password. Any username works, and an
// empty password turns the check off.
func requirePassword(password string, next http.Handler) http.Handler {
	if password == "" {
		return next
	}
	want := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, given, sent := r.BasicAuth()
		got := sha256.Sum256([]byte(given))
		if sent && subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if sent {
			log.Printf("wrong password from %s", r.RemoteAddr)
			time.Sleep(time.Second) // slows down guessing
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="MAM Spender", charset="UTF-8"`)
		fail(w, http.StatusUnauthorized, errors.New("password required"))
	})
}

func newHandler(e *Engine) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; frame-ancestors 'none'")
		http.ServeFileFS(w, r, web, "web/index.html")
	})
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		writeState(w, e)
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var set Settings
		if !readJSON(w, r, &set) {
			return
		}
		if err := e.setSettings(set); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		writeState(w, e)
	})
	mux.HandleFunc("POST /api/token", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Token string }
		if !readJSON(w, r, &in) {
			return
		}
		token, err := parseToken(in.Token)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := e.setToken(context.WithoutCancel(r.Context()), token); err != nil {
			fail(w, http.StatusBadGateway, err)
			return
		}
		writeState(w, e)
	})
	mux.HandleFunc("POST /api/run", func(w http.ResponseWriter, r *http.Request) {
		if err := e.manual(context.WithoutCancel(r.Context())); err != nil {
			fail(w, http.StatusConflict, err)
			return
		}
		writeState(w, e)
	})
	// Stops other websites from posting here through your browser.
	return http.NewCrossOriginProtection().Handler(mux)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, errors.New("invalid request"))
		return false
	}
	return true
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

// writeState sends everything the page needs. The token itself never leaves the server.
func writeState(w http.ResponseWriter, e *Engine) {
	st := e.store.get()
	slices.Reverse(st.Activity)
	out := struct {
		State
		Token     bool   `json:"token"`
		Spare     bool   `json:"spareToken"`
		SaveError string `json:"saveError,omitempty"`
	}{State: st, Token: st.Token != "", Spare: st.SpareToken != ""}
	out.Activity = st.Activity[:min(len(st.Activity), 50)]
	if err := e.store.lastSaveErr(); err != nil {
		out.SaveError = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}
