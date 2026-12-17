package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/STUD-IT-team/bmstu-stud-web-backend/internal/config"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/minio/minio-go/v7"
)

func TestStrictBody(t *testing.T) {
	type sample struct {
		Approved bool   `json:"approved"`
		Text     string `json:"text"`
		Date     *int   `json:"date" input:"nullable"`
	}
	const ok = `{"approved":false,"text":"","date":null}`
	for _, body := range []string{"", "null", "[]", "{}", ok + "}", ok + "[]", ok + "x", ok + "null",
		`{"approved":false,"text":""}`, `{"approved":null,"text":"","date":null}`,
		`{"approved":false,"text":"","date":null,"extra":"x"}`, `{"approved":false,"text":"","date":null,"approved":true}`,
		`{"Approved":false,"text":"","date":null}`, `{"approved":false,"text":null,"date":null}`} {
		var dst sample
		if decode([]byte(body), &dst) == nil {
			t.Errorf("accepted %q", body)
		}
	}
	var dst sample
	if err := decode([]byte(ok+"  "), &dst); err != nil {
		t.Fatal(err)
	}
}

func TestRawToken(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	raw := bytes.Repeat([]byte{0xfa}, 32)
	valid := base64.RawURLEncoding.EncodeToString(raw)
	for _, tok := range []string{"", "667", "Bearer " + valid, valid + "=", "not-a-token", strings.Repeat("/", 43)} {
		r.Header.Set("Authorization", tok)
		if _, err := tokenDigest(r); err == nil {
			t.Fatalf("invalid token accepted")
		}
	}
	r.Header.Set("Authorization", valid)
	d, err := tokenDigest(r)
	want := sha256.Sum256(raw)
	if err != nil || !bytes.Equal(d, want[:]) {
		t.Fatalf("bad digest")
	}
	r.Header.Add("Authorization", valid)
	if _, err = tokenDigest(r); err == nil {
		t.Fatal("duplicate header accepted")
	}
}

func TestPermissions(t *testing.T) {
	member := actor{ID: 1}
	boss := actor{ID: 2, Clubs: []int{1, 4}}
	root := actor{ID: 3, Admin: true}
	for _, tc := range []struct {
		a     actor
		p     permission
		club  int
		allow bool
	}{
		{actor{}, public, 0, true}, {actor{}, authenticated, 0, false},
		{member, authenticated, 0, true}, {member, leader, 0, false}, {member, admin, 0, false},
		{member, ownClub, 1, false}, {boss, leader, 0, true}, {boss, admin, 0, false},
		{boss, ownClub, 4, true}, {boss, ownClub, 2, false}, {root, ownClub, 0, false},
		{root, admin, 0, true}, {root, leader, 0, true}, {root, ownClub, 3, true},
	} {
		if tc.a.can(tc.p, tc.club) != tc.allow {
			t.Errorf("wrong permission for %+v", tc)
		}
	}
}

func TestRoutesFailClosedWithoutCredentials(t *testing.T) {
	h := New(nil, nil, config.Config{BasePath: "/"}).Handler()
	paths := []string{"POST /guard/logout/", "GET /guard/me/", "GET /members/", "GET /members/1", "GET /members/search/one", "POST /members/",
		"GET /admin/events/", "GET /admin/events/1", "GET /admin/feed/", "GET /admin/feed/1", "POST /media/public/", "POST /media/private/", "PUT /media/main/video",
		"GET /clubs/clearance/post/", "GET /clubs/clearance/update/1", "GET /clubs/clearance/delete/1", "GET /clubs/media/clearance/update/1",
		"GET /clubs/media/clearance/delete/1", "GET /clubs/media/clearance/post/1", "PUT /members/1", "DELETE /members/1"}
	for _, base := range []string{"/events/", "/feed/", "/feed/encounters/", "/documents/", "/documents/categories/", "/media/default/", "/clubs/", "/clubs/media/"} {
		post := base
		if base == "/clubs/media/" {
			post += "1"
		}
		paths = append(paths, "POST "+post, "PUT "+base+"1", "DELETE "+base+"1")
	}
	for _, route := range paths {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 || !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s returned %d %q", route, w.Code, w.Body.String())
		}
	}
}

func TestOriginAndBasePath(t *testing.T) {
	const origin = "https://site.test"
	h := New(nil, nil, config.Config{BasePath: "/api/", FrontendPublicURL: origin}).Handler()
	for _, tc := range []struct {
		op, path, origin string
		status           int
	}{
		{"GET", "/healthz", "", 200}, {"GET", "/api/guard/me/", "", 401}, {"GET", "/guard/me/", "", 404},
		{"OPTIONS", "/api/guard/login/", origin, 405}, {"OPTIONS", "/api/guard/login/", "https://other.test", 403},
		{"POST", "/api/guard/login/", "https://other.test", 403},
	} {
		r := httptest.NewRequest(tc.op, tc.path, nil)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%+v got %d", tc, w.Code)
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("only Traefik should emit CORS headers")
		}
	}
}

func TestETag(t *testing.T) {
	r := httptest.NewRequest("PUT", "/", nil)
	if err := requireVersion(r, `"x"`); err == nil {
		t.Fatal("missing tag accepted")
	}
	for _, h := range []string{`"y"`, `W/"x"`, "*"} {
		r.Header.Set("If-Match", h)
		if err := requireVersion(r, `"x"`); err == nil {
			t.Fatal("stale tag accepted")
		}
	}
	r.Header.Set("If-Match", `"x"`)
	if err := requireVersion(r, `"x"`); err != nil {
		t.Fatal(err)
	}
}

func TestEventRange(t *testing.T) {
	for _, tc := range []struct {
		query, body      string
		valid, inclusive bool
	}{
		{"?from=2026-01-01T00:00:00Z&to=2026-02-01T00:00:00Z", "", true, false},
		{"", `{"from":"2026-01-01T00:00:00Z","to":"2026-02-01T00:00:00Z"}`, true, true},
		{"?from=2026-02-01T00:00:00Z&to=2026-02-01T00:00:00Z", "", false, false},
		{"?from=x&to=y", "", false, false}, {"?from=x", "", false, false}, {"", "{}", false, false},
	} {
		s := call{r: httptest.NewRequest("GET", "/events/range/"+tc.query, strings.NewReader(tc.body)), w: httptest.NewRecorder()}
		_, _, inclusive, err := s.eventRange()
		if (err == nil) != tc.valid || tc.valid && inclusive != tc.inclusive {
			t.Errorf("wrong range behavior %+v", tc)
		}
	}
}

func TestSafeErrors(t *testing.T) {
	for _, err := range []error{errors.New("secret"), &pgconn.PgError{Code: "23503", Message: "secret"}, &http.MaxBytesError{Limit: 12}} {
		w := httptest.NewRecorder()
		fail(w, err)
		if strings.Contains(w.Body.String(), "secret") || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("unsafe error: %s", w.Body)
		}
	}
}

type fakeDB struct {
	db
	err error
}

func (d fakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("INSERT 0 1"), d.err
}

type fakeStore struct {
	puts  map[string][]byte
	fault string
}

func (f fakeStore) PutObject(_ context.Context, b, k string, r io.Reader, _ int64, _ minio.PutObjectOptions) (minio.UploadInfo, error) {
	if f.fault == "put" {
		return minio.UploadInfo{}, errors.New("unavailable")
	}
	key := b + "/" + k
	if _, exists := f.puts[key]; exists {
		return minio.UploadInfo{}, fmt.Errorf("would overwrite %s", key)
	}
	data, err := io.ReadAll(r)
	f.puts[key] = data
	return minio.UploadInfo{}, err
}
func (f fakeStore) StatObject(_ context.Context, b, k string, _ minio.StatObjectOptions) (minio.ObjectInfo, error) {
	if f.fault == "stat" {
		return minio.ObjectInfo{}, errors.New("unavailable")
	}
	return minio.ObjectInfo{Size: int64(len(f.puts[b+"/"+k]))}, nil
}

func TestImmutableUploads(t *testing.T) {
	image, err := placeholder()
	if err != nil {
		t.Fatal(err)
	}
	existing := map[string][]byte{"images/photo.png": []byte("original")}
	for _, fault := range []string{"sql", "put", "stat", "", ""} {
		d := fakeDB{}
		if fault == "sql" {
			d.err = errors.New("insert failed")
		}
		s := call{ctx: context.Background(), db: d, API: &API{objects: fakeStore{existing, fault}}}
		before := len(existing)
		item, err := s.stage("images", "photo.png", bytes.NewReader(image), int64(len(image)), imageLimit)
		if (err != nil) != (fault != "") {
			t.Errorf("%q %v", fault, err)
		}
		if string(existing["images/photo.png"]) != "original" {
			t.Fatal("damaged prior bytes")
		}
		if fault == "sql" && len(existing) != before {
			t.Fatal("put after reservation failure")
		}
		if fault == "" && !bytes.Equal(existing["images/"+item.key], image) {
			t.Fatal("corrupt upload")
		}
	}
	if len(existing) != 4 {
		t.Fatal("expected 3 unique immutable keys and the old object")
	}
}
func TestUploadBoundaries(t *testing.T) {
	data, err := placeholder()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = contentType(strings.Repeat("ф", 100)+".png", data, imageLimit); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"photo.exe", "photo.jpg", "../photo.png", "photo", "photo.png\n"} {
		if _, err = contentType(name, data, imageLimit); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	s := call{}
	if _, err = s.stage("bucket", "movie.mp4", nil, videoLimit+1, videoLimit); !errors.Is(err, oversized) {
		t.Fatal("no body cap")
	}
}
