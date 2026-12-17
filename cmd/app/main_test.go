package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/config"
)

func TestOccupiedPortIsFatal(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c := config.Config{Port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := serve(ctx, c, http.NotFoundHandler()); err == nil {
		t.Fatal("listen error lost")
	}
}

func TestUnknownCommand(t *testing.T) {
	if err := run(context.Background(), []string{"migrate"}); err == nil {
		t.Fatal("unexpected success")
	}
}

func TestObserveRedactsInput(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /members/search/{name}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-ID", "trace")
		w.WriteHeader(http.StatusForbidden)
	})
	r := httptest.NewRequest("GET", "/members/search/private-name?q=private-query", nil)
	r.Header.Set("Authorization", "private-token")
	observe(mux, nil, log).ServeHTTP(httptest.NewRecorder(), r)
	s := out.String()
	if strings.Contains(s, "private-") || !strings.Contains(s, "trace") || !strings.Contains(s, "403") || !strings.Contains(s, "{name}") {
		t.Fatal("unsafe or incomplete log")
	}
}
