package app

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

type actor struct {
	ID    int    `json:"id"`
	Login string `json:"login"`
	Admin bool   `json:"is_admin"`
	Clubs []int  `json:"club_ids"`
}

func (a actor) can(p permission, club int) bool {
	switch p {
	case public:
		return true
	case authenticated:
		return a.ID > 0
	case admin:
		return a.Admin
	case leader:
		return a.Admin || len(a.Clubs) > 0
	case ownClub:
		return club > 0 && (a.Admin || slices.Contains(a.Clubs, club))
	default:
		return false
	}
}

func tokenDigest(r *http.Request) ([]byte, error) {
	token := r.Header.Get("Authorization")
	if len(token) != 43 || len(r.Header.Values("Authorization")) != 1 {
		return nil, unauthorized
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 {
		return nil, unauthorized
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func (s *call) authorize(p permission) error {
	if p == public {
		return nil
	}
	sum, err := tokenDigest(s.r)
	if err != nil {
		return err
	}
	var a actor
	err = s.db.QueryRow(s.ctx, `
 SELECT m.id,m.login,coalesce(m.is_admin,false),
 array(SELECT DISTINCT o.club_id FROM club_org o JOIN club_role r ON r.id=o.role_id
  WHERE o.member_id=m.id AND r.role_clearance=2 AND o.club_id>0 ORDER BY o.club_id)
 FROM app_session t JOIN member m ON m.id=t.member_id
 WHERE t.digest=$1 AND t.expires_at>clock_timestamp() AND m.id>0`, sum).Scan(&a.ID, &a.Login, &a.Admin, &a.Clubs)
	if errors.Is(err, pgx.ErrNoRows) {
		return unauthorized
	}
	if err != nil {
		return err
	}
	if !a.can(p, s.id) {
		return forbidden
	}
	s.actor = a
	return nil
}

// Process-wide budget, independent of untrusted proxy/IP headers.
type limiter struct {
	work     chan struct{}
	mu       sync.Mutex
	reset    time.Time
	attempts int
}

func (l *limiter) acquire() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().After(l.reset) {
		l.reset = time.Now().Add(time.Minute)
		l.attempts = 0
	}
	if l.attempts >= 90 {
		return busy
	}
	select {
	case l.work <- struct{}{}:
		l.attempts++
		return nil
	default:
		return busy
	}
}
func (l *limiter) release() { <-l.work }

func (s *call) me() error { s.response = s.actor; return nil }
func (s *call) login() error {
	var body struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if err := s.decode(&body); err != nil {
		return err
	}
	if err := s.authLimit.acquire(); err != nil {
		return err
	}
	defer s.authLimit.release()
	var hash []byte
	var member int
	err := s.db.QueryRow(s.ctx, `SELECT id,hash_password FROM member WHERE login=$1 AND id>0`, body.Login).Scan(&member, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		// Pay the normal bcrypt cost for unknown users as well.
		_, _ = bcrypt.GenerateFromPassword([]byte("no-account"), bcrypt.DefaultCost)
		return unauthorized
	}
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(body.Password)) != nil {
		return unauthorized
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	sum := sha256.Sum256(raw)
	if err = s.write(public, func() error {
		if _, e := s.db.Exec(s.ctx, `DELETE FROM app_session WHERE expires_at<=now()`); e != nil {
			return e
		}
		return s.exec(`INSERT INTO app_session(digest,member_id,expires_at)
   SELECT $1,id,now()+interval '24 hours' FROM member WHERE id=$2 AND hash_password=$3 AND login=$4`, sum[:], member, hash, body.Login)
	}); err != nil {
		return err
	}
	s.w.Header().Set("Authorization", base64.RawURLEncoding.EncodeToString(raw))
	return nil
}
func (s *call) logout() error {
	sum, err := tokenDigest(s.r)
	if err != nil {
		return err
	}
	return s.write(authenticated, func() error { return s.exec(`DELETE FROM app_session WHERE digest=$1`, sum) })
}

const memberSQL = `SELECT m.id,m.login,coalesce(m.name,'') AS name,coalesce(m.telegram,'') AS telegram,
 coalesce(m.vk,'') AS vk,coalesce(m.is_admin,false) AS is_admin,m.media_id,m.revision,
 json_build_object('id',i.id,'name',coalesce(i.name,''),'key',$1::text||'/'||i.key) AS media
 FROM member m JOIN mediafile i ON i.id=m.media_id WHERE m.id>0`

func (s *call) members() error {
	return s.list("members", memberSQL+` ORDER BY m.id`, s.cfg.ImageBucket)
}
func (s *call) member() error { return s.detail(memberSQL+` AND m.id=$2`, s.cfg.ImageBucket, s.id) }
func (s *call) searchMembers() error {
	name := s.r.PathValue("name")
	if !present(name) {
		return invalid
	}
	return s.list("members", `SELECT m.id,m.name,$1::text||'/'||i.key AS media_key
 FROM member m JOIN mediafile i ON i.id=m.media_id
 WHERE m.id>0 AND strpos(lower(m.name),lower($2))>0 ORDER BY m.name,m.id LIMIT 50`, s.cfg.ImageBucket, name)
}

func newPassword(password string) ([]byte, error) {
	if len(password) < 8 || len(password) > 72 {
		return nil, problem{400, "password_length"}
	}
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

func (s *call) createMember() error {
	var body struct {
		Name     string `json:"name"`
		Login    string `json:"login"`
		Password string `json:"password"`
		Telegram string `json:"telegram"`
		VK       string `json:"vk"`
		Admin    *bool  `json:"is_admin" input:"optional"`
		MediaID  *int   `json:"media_id" input:"optional"`
	}
	if err := s.decode(&body); err != nil {
		return err
	}
	if !present(body.Login) || len(body.Login) > 255 || !present(body.Name) {
		return invalid
	}
	p := public
	if s.actor.Admin {
		p = admin
		if body.Admin == nil {
			return invalid
		}
	} else if body.Admin != nil || body.MediaID != nil || s.r.Header.Get("Authorization") != "" {
		return forbidden
	}
	if err := s.authLimit.acquire(); err != nil {
		return err
	}
	defer s.authLimit.release()
	hash, err := newPassword(body.Password)
	if err != nil {
		return err
	}
	return s.write(p, func() error {
		if body.MediaID == nil {
			var id int
			e := s.db.QueryRow(s.ctx, `SELECT media_id FROM default_media ORDER BY random() LIMIT 1`).Scan(&id)
			if errors.Is(e, pgx.ErrNoRows) {
				return problem{503, "missing_default_media"}
			}
			if e != nil {
				return e
			}
			body.MediaID = &id
		}
		if *body.MediaID <= 0 {
			return invalid
		}
		e := s.created(`INSERT INTO member(login,hash_password,media_id,name,telegram,vk,is_admin)
   VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`, body.Login, hash, *body.MediaID, body.Name, body.Telegram, body.VK, body.Admin != nil && *body.Admin)
		if p == public {
			s.response = nil
		}
		return e
	})
}

func (s *call) editMember() error {
	var body struct {
		Name     string `json:"name"`
		Login    string `json:"login"`
		Telegram string `json:"telegram"`
		VK       string `json:"vk"`
		Admin    bool   `json:"is_admin"`
		MediaID  int    `json:"media_id"`
	}
	if s.r.Method == "PUT" {
		if err := s.decode(&body); err != nil {
			return err
		}
		if !present(body.Name) || !present(body.Login) || body.MediaID < 1 {
			return invalid
		}
	}
	return s.write(admin, func() error {
		if err := s.member(); err != nil {
			return err
		}
		if !body.Admin {
			var protected bool
			if err := s.db.QueryRow(s.ctx, `SELECT EXISTS(SELECT 1 FROM member WHERE id=$1 AND is_admin)
    AND NOT EXISTS(SELECT 1 FROM member WHERE id<>$1 AND id>0 AND is_admin)`, s.id).Scan(&protected); err != nil {
				return err
			}
			if protected {
				return problem{409, "last_admin"}
			}
		}
		if s.r.Method == "DELETE" {
			return s.exec(`DELETE FROM member WHERE id=$1`, s.id)
		}
		return s.exec(`UPDATE member SET name=$2,login=$3,telegram=$4,vk=$5,is_admin=$6,media_id=$7,revision=revision+1 WHERE id=$1`,
			s.id, body.Name, body.Login, body.Telegram, body.VK, body.Admin, body.MediaID)
	})
}
