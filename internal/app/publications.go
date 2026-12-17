package app

import (
	"net/url"
	"strings"
	"time"
)

// Historical columns hold wall-clock values. Convert explicitly without altering old rows.
const eventSQL = `SELECT e.id,e.title,e.description,e.prompt,e.media_id,e.revision,e.created_by,
 coalesce(e.approved,false) AS approved,coalesce(e.reg_url,'') AS reg_url,coalesce(e.feedback_url,'') AS feedback_url,
 e.date AT TIME ZONE 'Europe/Moscow' AS date,e.created_at AT TIME ZONE 'Europe/Moscow' AS created_at,
 e.reg_open_date AT TIME ZONE 'Europe/Moscow' AS reg_open_date,
 json_build_object('id',i.id,'name',coalesce(i.name,''),'key',$1::text||'/'||i.key) AS media
 FROM event e JOIN mediafile i ON i.id=e.media_id WHERE e.id>0`

const feedSQL = `SELECT e.id,e.title,e.description,e.media_id,e.revision,e.created_by,
 coalesce(e.approved,false) AS approved,coalesce(e.vk_post_url,'') AS vk_post_url,coalesce(e.views,0) AS views,
 e.created_at AT TIME ZONE 'Europe/Moscow' AS created_at,e.updated_at AT TIME ZONE 'Europe/Moscow' AS updated_at,
 json_build_object('id',i.id,'name',coalesce(i.name,''),'key',$1::text||'/'||i.key) AS media
 FROM feed e JOIN mediafile i ON i.id=e.media_id WHERE e.id>0`

func (s *call) publications(kind string, drafts bool) error {
	sql, table, order := eventSQL, "event", " ORDER BY e.date,e.id"
	if kind == "feed" {
		sql, table, order = feedSQL, "feed", " ORDER BY e.created_at DESC,e.id DESC"
	}
	if !drafts {
		sql += " AND e.approved"
	}
	detail := func() error { return s.detail(sql+" AND e.id=$2", s.cfg.ImageBucket, s.id) }
	if s.r.Method != "GET" {
		if s.r.Method == "DELETE" {
			return s.write(admin, func() error {
				if err := detail(); err != nil {
					return err
				}
				return s.exec("DELETE FROM "+table+" WHERE id=$1", s.id)
			})
		}
		if kind == "feed" {
			return s.editFeed(detail)
		}
		return s.editEvent(detail)
	}
	if s.id > 0 {
		return detail()
	}
	args := []any{s.cfg.ImageBucket}
	if title := s.r.PathValue("title"); title != "" {
		sql += " AND strpos(lower(e.title),lower($2))>0"
		args = append(args, title)
	}
	if strings.HasSuffix(s.r.URL.Path, "/events/range/") {
		from, to, inclusive, err := s.eventRange()
		if err != nil {
			return err
		}
		sql += " AND e.date >= ($2::timestamptz AT TIME ZONE 'Europe/Moscow')"
		op := "<"
		if inclusive {
			op = "<="
		}
		sql += " AND e.date " + op + " ($3::timestamptz AT TIME ZONE 'Europe/Moscow')"
		args = append(args, from, to)
	}
	return s.list(kind, sql+order, args...)
}

func (s *call) eventRange() (from, to time.Time, inclusive bool, err error) {
	q := s.r.URL.Query()
	if s.r.URL.RawQuery == "" {
		var legacy struct {
			From time.Time `json:"from"`
			To   time.Time `json:"to"`
		}
		if err = s.decode(&legacy); err != nil {
			return
		}
		from, to, inclusive = legacy.From, legacy.To, true
	} else {
		if len(q["from"]) != 1 || len(q["to"]) != 1 || len(q) != 2 || s.r.ContentLength != 0 {
			err = invalid
			return
		}
		from, err = time.Parse(time.RFC3339, q.Get("from"))
		if err != nil {
			err = invalid
			return
		}
		to, err = time.Parse(time.RFC3339, q.Get("to"))
		if err != nil {
			err = invalid
			return
		}
	}
	if from.Year() <= 1 || to.Year() <= 1 || from.After(to) || (!inclusive && from.Equal(to)) {
		err = invalid
	}
	return
}

func validURL(v string) bool {
	if v == "" {
		return true
	}
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func (s *call) editEvent(detail func() error) error {
	var b struct {
		Title       string     `json:"title"`
		Description string     `json:"description"`
		Prompt      string     `json:"prompt"`
		MediaID     int        `json:"media_id"`
		Date        time.Time  `json:"date"`
		Approved    bool       `json:"approved"`
		RegURL      string     `json:"reg_url"`
		RegDate     *time.Time `json:"reg_open_date" input:"nullable"`
		Feedback    string     `json:"feedback_url"`
		CreatedAt   time.Time  `json:"created_at" input:"optional"`
		CreatedBy   int        `json:"created_by" input:"optional"`
	}
	if err := s.decode(&b); err != nil {
		return err
	}
	if !present(b.Title) || b.MediaID <= 0 || b.Date.Year() <= 1 || b.RegDate != nil && b.RegDate.Year() <= 1 || !validURL(b.RegURL) || !validURL(b.Feedback) {
		return invalid
	}
	return s.write(admin, func() error {
		args := []any{b.Title, b.Description, b.Prompt, b.MediaID, b.Date, b.Approved, b.RegURL, b.RegDate, b.Feedback}
		if s.id == 0 {
			return s.created(`INSERT INTO event(title,description,prompt,media_id,date,approved,reg_url,reg_open_date,feedback_url,created_by,main_org,club_id,created_at)
    VALUES ($1,$2,$3,$4,$5::timestamptz AT TIME ZONE 'Europe/Moscow',$6,$7,$8::timestamptz AT TIME ZONE 'Europe/Moscow',$9,$10,$10,0,
    now() AT TIME ZONE 'Europe/Moscow') RETURNING id`, append(args, s.actor.ID)...)
		}
		if err := detail(); err != nil {
			return err
		}
		return s.exec(`UPDATE event SET title=$1,description=$2,prompt=$3,media_id=$4,date=$5::timestamptz AT TIME ZONE 'Europe/Moscow',
  approved=$6,reg_url=$7,reg_open_date=$8::timestamptz AT TIME ZONE 'Europe/Moscow',feedback_url=$9,revision=revision+1 WHERE id=$10`, append(args, s.id)...)
	})
}

func (s *call) editFeed(detail func() error) error {
	var b struct {
		Title       string    `json:"title"`
		Description string    `json:"description"`
		MediaID     int       `json:"media_id"`
		Approved    bool      `json:"approved"`
		VK          string    `json:"vk_post_url"`
		CreatedAt   time.Time `json:"created_at" input:"optional"`
		UpdatedAt   time.Time `json:"updated_at" input:"optional"`
		CreatedBy   int       `json:"created_by" input:"optional"`
		Views       int       `json:"views" input:"optional"`
	}
	if err := s.decode(&b); err != nil {
		return err
	}
	if !present(b.Title) || b.MediaID <= 0 || !validURL(b.VK) {
		return invalid
	}
	return s.write(admin, func() error {
		args := []any{b.Title, b.Description, b.MediaID, b.Approved, b.VK}
		if s.id == 0 {
			return s.created(`INSERT INTO feed(title,description,media_id,approved,vk_post_url,created_by,created_at,updated_at,views)
    VALUES($1,$2,$3,$4,$5,$6,now() AT TIME ZONE 'Europe/Moscow',now() AT TIME ZONE 'Europe/Moscow',0) RETURNING id`, append(args, s.actor.ID)...)
		}
		if err := detail(); err != nil {
			return err
		}
		return s.exec(`UPDATE feed SET title=$1,description=$2,media_id=$3,approved=$4,vk_post_url=$5,
    updated_at=now() AT TIME ZONE 'Europe/Moscow',revision=revision+1 WHERE id=$6`, append(args, s.id)...)
	})
}

func (s *call) encounters() error {
	if s.r.Method == "GET" {
		id, err := parseID(s.r.PathValue("club"), true)
		if err != nil {
			return err
		}
		return s.list("encounter", `SELECT id,coalesce(count,'') AS count,coalesce(description,'') AS description,club_id FROM encounter WHERE club_id=$1 ORDER BY id`, id)
	}
	var b struct {
		Count       string `json:"count"`
		Description string `json:"description"`
		ClubID      int    `json:"club_id"`
	}
	if s.r.Method != "DELETE" {
		if err := s.decode(&b); err != nil {
			return err
		}
		if b.ClubID < 0 {
			return invalid
		}
	}
	return s.write(admin, func() error {
		switch s.r.Method {
		case "POST":
			return s.created(`INSERT INTO encounter(count,description,club_id) VALUES($1,$2,$3) RETURNING id`, b.Count, b.Description, b.ClubID)
		case "DELETE":
			return s.exec(`DELETE FROM encounter WHERE id=$1`, s.id)
		default:
			return s.exec(`UPDATE encounter SET count=$1,description=$2,club_id=$3 WHERE id=$4`, b.Count, b.Description, b.ClubID, s.id)
		}
	})
}
