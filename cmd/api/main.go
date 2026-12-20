package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var version = "dev"

func routes(ping func(context.Context) error, videos *library) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": version})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "application/json")
		if ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"status":"database_unavailable"}`))
			return
		}
		w.Write([]byte(`{"status":"ready"}`))
	})
	if videos != nil {
		if videos.reader != nil {
			mux.Handle("/v1/invitations", videos)
			mux.Handle("/v1/invitations/", videos)
			mux.HandleFunc("/v1/reader/", videos.serveReader)
		}
		mux.Handle("/v1/plan", videos)
		mux.Handle("/v1/workspace", videos)
		mux.Handle("/v1/workspace/", videos)
		mux.Handle("/v1/chats", videos)
		mux.Handle("/v1/chats/", videos)
		mux.Handle("/v1/posts", videos)
		mux.Handle("/v1/posts/", videos)
		mux.Handle("/v1/videos", videos)
		mux.Handle("/v1/videos/", videos)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && (videos == nil || r.Method != http.MethodPost) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	videos, err := openLibrary(ctx, pool)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: ":8080", Handler: routes(pool.Ping, videos), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}

func main() {
	if err := run(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("API stopped", "error", err)
		os.Exit(1)
	}
}
