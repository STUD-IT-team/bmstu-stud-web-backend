package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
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
