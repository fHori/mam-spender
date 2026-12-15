package main

import (
	"context"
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
		Handler:           newHandler(engine),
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
