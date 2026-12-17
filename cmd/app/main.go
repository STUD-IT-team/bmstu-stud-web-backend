package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/app"
	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/config"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("app stopped", "reason", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	mode := "serve"
	if len(args) == 1 {
		mode = args[0]
	}
	if len(args) > 1 || (mode != "serve" && mode != "healthcheck" && mode != "bootstrap") {
		return errors.New("usage: app [serve|healthcheck|bootstrap]")
	}
	c, err := config.Load()
	if err != nil {
		return err
	}
	if mode == "healthcheck" {
		return check(ctx, c)
	}
	dsn := url.URL{Scheme: "postgres", Host: net.JoinHostPort(c.DBHost, c.DBPort), Path: "/" + c.DBName, User: url.User(c.DBUser)}
	q := url.Values{"sslmode": {"verify-full"}, "sslrootcert": {c.CAFile}, "connect_timeout": {"5"}, "application_name": {"stud-api"}}
	dsn.RawQuery = q.Encode()
	pc, err := pgxpool.ParseConfig(dsn.String())
	if err != nil {
		return errors.New("invalid postgres settings")
	}
	pc.ConnConfig.Password = c.DBPassword
	pc.ConnConfig.Fallbacks = nil
	pc.ConnConfig.TLSConfig = &tls.Config{RootCAs: c.Roots, ServerName: c.DBHost, MinVersion: tls.VersionTLS12}
	pc.MaxConns = 16
	pc.MaxConnIdleTime = 5 * time.Minute
	pc.MaxConnLifetime = time.Hour
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return errors.New("cannot create postgres pool")
	}
	defer pool.Close()
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{RootCAs: c.Roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 45 * time.Second, ExpectContinueTimeout: time.Second,
		IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16,
	}
	defer transport.CloseIdleConnections()
	client, err := minio.New(c.S3Endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(c.S3AccessKey, c.S3SecretKey, ""), Secure: true,
		Transport: transport, Region: "us-east-1", BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return errors.New("invalid S3 settings")
	}
	api := app.New(pool, client, c)
	if mode == "bootstrap" {
		pass, err := config.Secret("BOOTSTRAP_PASSWORD")
		if err != nil {
			return err
		}
		login := os.Getenv("BOOTSTRAP_LOGIN")
		if login == "" || len(pass) < 8 || len(pass) > 72 {
			return errors.New("invalid bootstrap credentials")
		}
		initCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err = api.Bootstrap(initCtx, login, pass); err != nil {
			return errors.New("bootstrap failed, check migrations, existing records and storage grants")
		}
		return nil
	}
	return serve(ctx, c, observe(api.Handler(), pool, slog.Default()))
}

func check(ctx context.Context, c config.Config) error {
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: c.Roots, ServerName: c.ServerName, MinVersion: tls.VersionTLS12},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://127.0.0.1:"+c.Port+"/readyz", nil)
	if err != nil {
		return errors.New("invalid probe address")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("readiness connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("not ready: HTTP %d", resp.StatusCode)
	}
	return nil
}

func serve(ctx context.Context, c config.Config, h http.Handler) error {
	srv := http.Server{Addr: ":" + c.Port, Handler: h,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 4 * time.Minute, WriteTimeout: 5 * time.Minute,
		IdleTimeout: 75 * time.Second, MaxHeaderBytes: 32 << 10,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{c.Certificate}},
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, "", "") }()
	slog.Info("serving HTTPS", "port", c.Port, "certificate_expires", c.Certificate.Leaf.NotAfter)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := srv.Shutdown(deadline); err != nil {
			_ = srv.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
