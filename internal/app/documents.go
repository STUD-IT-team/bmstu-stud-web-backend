package app

import "bytes"

func (s *call) documents() error {
	query := `SELECT id,coalesce(name,'') AS name,key,club_id,category_id FROM document`
	if s.id > 0 {
		return s.detail(query+" WHERE id=$1", s.id)
	}
	var args []any
	for _, filter := range []string{"club", "category"} {
		if raw := s.r.PathValue(filter); raw != "" {
			id, err := parseID(raw, filter == "club")
			if err != nil {
				return err
			}
			query += " WHERE " + filter + "_id=$1"
			args = append(args, id)
		}
	}
	return s.list("documents", query+" ORDER BY id", args...)
}
func (s *call) editDocument() error {
	if s.r.Method == "DELETE" {
		return s.write(admin, func() error { return s.exec(`DELETE FROM document WHERE id=$1`, s.id) })
	}
	if err := s.acquireUpload(); err != nil {
		return err
	}
	defer s.releaseUpload()
	var b struct {
		Name     string `json:"name"`
		Data     []byte `json:"data"`
		Club     int    `json:"club_id"`
		Category int    `json:"category_id"`
	}
	if err := s.decodeSize(&b, 21<<20); err != nil {
		return err
	}
	if b.Category < 1 || b.Club < 0 {
		return invalid
	}
	item, err := s.stage(s.cfg.DocumentBucket, b.Name, bytes.NewReader(b.Data), int64(len(b.Data)), documentLimit)
	if err != nil {
		return err
	}
	return s.bind(item, admin, func() error {
		var duplicate bool
		if e := s.db.QueryRow(s.ctx, `SELECT EXISTS(SELECT 1 FROM document WHERE club_id=$1 AND category_id=$2 AND name=$3 AND id<>$4)`,
			b.Club, b.Category, b.Name, s.id).Scan(&duplicate); e != nil {
			return e
		}
		if duplicate {
			return problem{409, "document_exists"}
		}
		if s.id == 0 {
			if e := s.db.QueryRow(s.ctx, `INSERT INTO document(name,key,club_id,category_id) VALUES($1,$2,$3,$4) RETURNING id`, item.name, item.key, b.Club, b.Category).Scan(&s.id); e != nil {
				return e
			}
			s.status = 201
		} else if e := s.exec(`UPDATE document SET name=$1,key=$2,club_id=$3,category_id=$4 WHERE id=$5`, item.name, item.key, b.Club, b.Category, s.id); e != nil {
			return e
		}
		s.response = object{"id": s.id, "new_key": item.key}
		return nil
	})
}

func (s *call) categories() error {
	if s.r.Method == "GET" {
		query := `SELECT id,coalesce(name,'') AS name FROM category`
		if s.id > 0 {
			return s.detail(query+" WHERE id=$1", s.id)
		}
		return s.list("categories", query+" ORDER BY id")
	}
	var b struct {
		Name string `json:"name"`
	}
	if s.r.Method != "DELETE" {
		if err := s.decode(&b); err != nil {
			return err
		}
		if !present(b.Name) {
			return invalid
		}
	}
	return s.write(admin, func() error {
		switch s.r.Method {
		case "POST":
			return s.created(`INSERT INTO category(name) VALUES($1) RETURNING id`, b.Name)
		case "DELETE":
			return s.exec(`DELETE FROM category WHERE id=$1`, s.id)
		default:
			return s.exec(`UPDATE category SET name=$1 WHERE id=$2`, b.Name, s.id)
		}
	})
}
