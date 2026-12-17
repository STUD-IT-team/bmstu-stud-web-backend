package main

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Report API route patterns only. Raw paths can include member names, and query
// strings, request headers and bodies are never part of these records.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 && code >= 200 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}
func observe(next http.Handler, pool *pgxpool.Pool, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		out := &statusWriter{ResponseWriter: w}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		req := r.WithContext(ctx)
		next.ServeHTTP(out, req)
		if out.code == 0 {
			out.code = http.StatusOK
		}
		if out.code == http.StatusOK && (req.Pattern == "GET /healthz" || req.Pattern == "GET /readyz") {
			return
		}
		route := req.Pattern
		if route == "" {
			route = "unmatched"
		}
		attrs := []any{"request_id", w.Header().Get("X-Request-ID"), "route", route, "status", out.code, "latency_ms", time.Since(start).Milliseconds()}
		if pool != nil {
			stat := pool.Stat()
			attrs = append(attrs, "db_acquired", stat.AcquiredConns(), "db_max", stat.MaxConns(), "db_wait_count", stat.EmptyAcquireCount())
		}
		log.Info("request", attrs...)
	})
}
