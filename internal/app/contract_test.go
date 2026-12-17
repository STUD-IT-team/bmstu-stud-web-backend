package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/config"
	"github.com/jackc/pgx/v5"
)

func TestOpenAPIRoutes(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	data, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	mux := New(nil, nil, config.Config{BasePath: "/"}).routes()
	vars := regexp.MustCompile(`\{[a-z]+\}`)
	seen := 0
	for path, methods := range spec.Paths {
		for method := range methods {
			seen++
			op := strings.ToUpper(method)
			target := vars.ReplaceAllString(path, "1")
			_, pattern := mux.Handler(httptest.NewRequest(op, target, nil))
			actual := vars.ReplaceAllString(strings.TrimSuffix(pattern, "{$}"), "1")
			if actual != op+" "+target {
				t.Errorf("%s %s routed to %q", op, path, pattern)
			}
		}
	}
	if seen < 60 {
		t.Errorf("only %d documented operations", seen)
	}
}

func TestNestedInput(t *testing.T) {
	for _, raw := range []string{
		`{"member_id":1,"role_name":"lead","role_spec":null}`,
		`{"member_id":1,"role_name":"lead","role_spec":"","membership_id":null}`,
		`{"member_id":1,"role_name":"lead","role_spec":"","unknown":true}`,
		`{"member_id":1,"member_id":2,"role_name":"lead","role_spec":""}`,
		`{"member_id":1,"role_name":"lead"}`, "null",
	} {
		var org organizer
		if json.Unmarshal([]byte(raw), &org) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	var photo photoInput
	for _, raw := range []string{`{"media_id":1}`, `{"ref_number":null,"media_id":2}`} {
		if json.Unmarshal([]byte(raw), &photo) == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	if err := json.Unmarshal([]byte(`{"ref_number":0,"media_id":2}`), &photo); err != nil {
		t.Fatal(err)
	}
}

func TestHeadIsReadOnly(t *testing.T) {
	h := New(nil, nil, config.Config{BasePath: "/"}).Handler()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("HEAD", "/api/echo", nil)
	h.ServeHTTP(w, req)
	if req.Method != "HEAD" || w.Code != 200 || w.Body.Len() != 0 {
		t.Fatal("HEAD must preserve original request and omit body")
	}
}

type brokenRows struct {
	pgx.Rows
	scanned, closed  bool
	scanErr, lateErr error
}

func (r *brokenRows) Close()     { r.closed = true }
func (r *brokenRows) Next() bool { return !r.scanned }
func (r *brokenRows) Scan(dest ...any) error {
	r.scanned = true
	*dest[0].(*json.RawMessage) = json.RawMessage(`{"id":1}`)
	return r.scanErr
}
func (r *brokenRows) Err() error { return r.lateErr }

type brokenQuery struct {
	db
	r   *brokenRows
	err error
}

func (d brokenQuery) Query(context.Context, string, ...any) (pgx.Rows, error) { return d.r, d.err }

func TestPartialSnapshotNeverPublished(t *testing.T) {
	failure := errors.New("query failure")
	for _, d := range []brokenQuery{
		{err: failure},
		{r: &brokenRows{scanErr: failure}},
		{r: &brokenRows{lateErr: failure}},
	} {
		c := call{ctx: context.Background(), db: d}
		if err := c.list("clubs", "SELECT 1"); !errors.Is(err, failure) || c.response != nil {
			t.Fatalf("exposed partial data: err=%v response=%v", err, c.response)
		}
		if d.r != nil && !d.r.closed {
			t.Fatal("cursor left open")
		}
	}
}
