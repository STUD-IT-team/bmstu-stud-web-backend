package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
)

type API struct {
	pool      *pgxpool.Pool
	objects   objectStore
	cfg       config.Config
	authLimit limiter
	uploads   chan struct{}
}

func New(pool *pgxpool.Pool, client *minio.Client, c config.Config) *API {
	return &API{pool: pool, objects: client, cfg: c, authLimit: limiter{work: make(chan struct{}, 4)}, uploads: make(chan struct{}, 2)}
}

type db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

type call struct {
	*API
	r        *http.Request
	w        http.ResponseWriter
	ctx      context.Context
	db       db
	id       int
	actor    actor
	status   int
	response any
}

type object = map[string]any
type action func(*call) error

type permission int

const (
	public permission = iota
	authenticated
	admin
	leader
	ownClub
)

func (a *API) Handler() http.Handler { return a.headers(a.routes()) }

func (a *API) routes() *http.ServeMux {
	mux := http.NewServeMux()
	prefix := strings.TrimSuffix(a.cfg.BasePath, "/")
	route := func(method, path string, p permission, fn action) {
		mux.HandleFunc(method+" "+prefix+path, a.endpoint(p, fn))
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", a.endpoint(public, (*call).ready))
	route("GET", "/api/echo", public, func(s *call) error { s.response = object{"message": "ok"}; return nil })
	route("POST", "/guard/login/{$}", public, (*call).login)
	route("POST", "/guard/logout/{$}", authenticated, (*call).logout)
	route("POST", "/guard/register/{$}", public, (*call).createMember)
	route("GET", "/guard/me/{$}", authenticated, (*call).me)
	route("GET", "/members/{$}", admin, (*call).members)
	route("GET", "/members/{id}", admin, (*call).member)
	route("GET", "/members/search/{name}", leader, (*call).searchMembers)
	route("POST", "/members/{$}", admin, (*call).createMember)
	route("PUT", "/members/{id}", admin, (*call).editMember)
	route("DELETE", "/members/{id}", admin, (*call).editMember)
	for _, kind := range []string{"feed", "events"} {
		for _, op := range []string{"GET", "PUT", "DELETE", "POST"} {
			path := "/" + kind + "/{id}"
			if op == "POST" {
				path = "/" + kind + "/{$}"
			}
			fn := func(s *call) error { return s.publications(kind, op != "GET") }
			if op == "GET" {
				route("GET", path, public, fn)
				route("GET", "/"+kind+"/{$}", public, fn)
				drafts := func(s *call) error { return s.publications(kind, true) }
				route("GET", "/admin"+path, admin, drafts)
				route("GET", "/admin/"+kind+"/{$}", admin, drafts)
			} else {
				route(op, path, admin, fn)
			}
		}
	}
	route("GET", "/events/range/{$}", public, func(s *call) error { return s.publications("events", false) })
	route("GET", "/feed/search/{title}", public, func(s *call) error { return s.publications("feed", false) })
	route("GET", "/feed/encounters/{club}", public, (*call).encounters)

	route("GET", "/clubs/{$}", public, (*call).clubs)
	route("GET", "/clubs/type/{type}", public, (*call).clubs)
	route("GET", "/clubs/search/{name}", public, (*call).clubs)
	route("GET", "/clubs/{id}", public, (*call).club)
	route("GET", "/clubs/members/{id}", public, (*call).club)
	route("POST", "/clubs/{$}", admin, (*call).editClub)
	route("PUT", "/clubs/{id}", ownClub, (*call).editClub)
	route("DELETE", "/clubs/{id}", admin, (*call).editClub)
	route("GET", "/clubs/media/{id}", public, (*call).album)
	route("GET", "/clubs/clearance/post/{$}", authenticated, (*call).clearance)
	route("GET", "/clubs/media/clearance/post/{id}", authenticated, (*call).clearance)
	for _, op := range []string{"update", "delete"} {
		route("GET", "/clubs/clearance/"+op+"/{id}", authenticated, (*call).clearance)
		route("GET", "/clubs/media/clearance/"+op+"/{id}", authenticated, (*call).clearance)
	}
	route("GET", "/media/default/{$}", public, (*call).defaults)
	route("GET", "/media/default/{id}", public, (*call).defaults)
	route("GET", "/media/main/video", public, (*call).video)
	route("PUT", "/media/main/video", admin, (*call).uploadVideo)
	route("POST", "/media/private/{$}", leader, (*call).uploadImage)
	route("POST", "/media/public/{$}", admin, (*call).uploadImage)
	route("GET", "/documents/{$}", public, (*call).documents)
	route("GET", "/documents/{id}", public, (*call).documents)
	route("GET", "/documents/search_category/{category}", public, (*call).documents)
	route("GET", "/documents/search_club/{club}", public, (*call).documents)
	route("GET", "/documents/categories/{$}", public, (*call).categories)
	route("GET", "/documents/categories/{id}", public, (*call).categories)
	for _, op := range []string{"POST", "PUT", "DELETE"} {
		suffix := "/{id}"
		if op == "POST" {
			suffix = "/{$}"
		}
		route(op, "/feed/encounters"+suffix, admin, (*call).encounters)
		route(op, "/media/default"+suffix, admin, (*call).editDefault)
		route(op, "/documents"+suffix, admin, (*call).editDocument)
		route(op, "/documents/categories"+suffix, admin, (*call).categories)
		route(op, "/clubs/media/{id}", ownClub, (*call).editAlbum)
	}
	return mux
}

func (a *API) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Request-ID", rand.Text())
		h.Add("Vary", "Origin")
		if origin := r.Header.Get("Origin"); origin != "" && origin != a.cfg.FrontendPublicURL {
			fail(w, forbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *API) endpoint(p permission, fn action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		head := r.Method == http.MethodHead
		timeout := 3 * time.Minute
		if r.Method == http.MethodGet || head {
			timeout = 20 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		if head {
			r.Method = http.MethodGet
		}
		s := &call{API: a, r: r, w: w, ctx: ctx, db: a.pool, status: http.StatusOK}
		if id := r.PathValue("id"); id != "" {
			v, err := parseID(id, false)
			if err != nil {
				fail(w, err)
				return
			}
			s.id = v
		}
		if err := s.authorize(p); err != nil {
			fail(w, err)
			return
		}
		if err := fn(s); err != nil {
			fail(w, err)
			return
		}
		if s.response != nil {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(s.status)
		if s.response != nil && !head {
			_ = json.NewEncoder(w).Encode(s.response)
		}
	}
}

func parseID(raw string, zero bool) (int, error) {
	id, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || id < 0 || (!zero && id == 0) || strconv.FormatInt(id, 10) != raw {
		return 0, invalid
	}
	return int(id), nil
}

type problem struct {
	status int
	code   string
}

func (p problem) Error() string { return p.code }

var (
	invalid      = problem{400, "invalid_request"}
	unauthorized = problem{401, "invalid_session"}
	forbidden    = problem{403, "forbidden"}
	missing      = problem{404, "not_found"}
	conflict     = problem{409, "conflict"}
	oversized    = problem{413, "too_large"}
	unsupported  = problem{415, "unsupported_type"}
	busy         = problem{429, "too_many_requests"}
	unavailable  = problem{503, "unavailable"}
)

func fail(w http.ResponseWriter, err error) {
	var p problem
	var pg *pgconn.PgError
	var limit *http.MaxBytesError
	switch {
	case errors.As(err, &p):
	case errors.Is(err, pgx.ErrNoRows):
		p = missing
	case errors.As(err, &limit):
		p = oversized
	case errors.As(err, &pg) && slices.Contains([]string{"23503", "23505", "23514", "40001", "40P01"}, pg.Code):
		p = conflict
	case errors.As(err, &pg) && strings.HasPrefix(pg.Code, "22"):
		p = invalid
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		p = unavailable
	default:
		p = problem{500, "internal_error"}
	}
	rid := w.Header().Get("X-Request-ID")
	if p.status >= 500 {
		code := ""
		if pg != nil {
			code = pg.Code
		}
		slog.Error("API request failed", "request_id", rid, "class", fmt.Sprintf("%T", err), "sqlstate", code)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(p.status)
	_ = json.NewEncoder(w).Encode(object{"code": p.code, "message": http.StatusText(p.status), "request_id": rid})
}

// Only a short SQL transaction holds the lock. Hashes, body reads and object transfers happen first.
// Read committed gives the authorization query a fresh snapshot after waiting for another writer.
func (s *call) write(p permission, fn func() error) error {
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	s.ctx = ctx
	tx, err := s.pool.Begin(s.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(s.ctx) }()
	if _, err = tx.Exec(s.ctx, `SELECT pg_advisory_xact_lock(64890276)`); err != nil {
		return err
	}
	s.db = tx
	if err = s.authorize(p); err != nil {
		return err
	}
	if err = fn(); err != nil {
		return err
	}
	return tx.Commit(s.ctx)
}

func (s *call) exec(sql string, args ...any) error {
	tag, err := s.db.Exec(s.ctx, sql, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return missing
	}
	return nil
}

func (s *call) created(sql string, args ...any) error {
	var id int
	if err := s.db.QueryRow(s.ctx, sql, args...).Scan(&id); err != nil {
		return err
	}
	s.status = 201
	s.response = object{"id": id}
	return nil
}

// Queries supplied by handlers use explicit projections, never the entire credential row.
func (s *call) list(key, sql string, args ...any) error {
	rows, err := s.db.Query(s.ctx, `SELECT row_to_json(item) FROM (`+sql+`) AS item`, args...)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	if err != nil {
		return err
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	s.response = object{key: items}
	return nil
}
func (s *call) detail(sql string, args ...any) error {
	var raw json.RawMessage
	if err := s.db.QueryRow(s.ctx, `SELECT row_to_json(item) FROM (`+sql+`) AS item`, args...).Scan(&raw); err != nil {
		return err
	}
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(raw))
	if s.r.Method == "GET" {
		s.w.Header().Set("ETag", tag)
		s.response = raw
		return nil
	}
	return requireVersion(s.r, tag)
}
func requireVersion(r *http.Request, tag string) error {
	if r.Header.Get("If-Match") == "" {
		return problem{428, "version_required"}
	}
	if len(r.Header.Values("If-Match")) != 1 || r.Header.Get("If-Match") != tag {
		return problem{412, "stale_version"}
	}
	return nil
}
