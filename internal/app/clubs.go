package app

import (
	"strings"

	"github.com/jackc/pgx/v5"
)

func (s *call) clearance() error {
	allow := s.actor.Admin
	if s.id > 0 {
		if err := s.db.QueryRow(s.ctx, `SELECT id FROM club WHERE id=$1`, s.id).Scan(&s.id); err != nil {
			return err
		}
		if !strings.Contains(s.r.Pattern, "/clubs/clearance/delete/") {
			allow = s.actor.can(ownClub, s.id)
		}
	}
	s.response = object{"access": allow, "comment": ""}
	return nil
}

const clubFields = `c.id,coalesce(c.name,'') AS name,coalesce(c.short_name,'') AS short_name,coalesce(c.short_description,'') AS short_description,
 coalesce(c.type,'') AS type,coalesce(c.vk_url,'') AS vk_url,coalesce(c.tg_url,'') AS tg_url,
 json_build_object('id',i.id,'name',coalesce(i.name,''),'key',$1::text||'/'||i.key) AS logo`
const clubFrom = ` FROM club c JOIN mediafile i ON i.id=c.logo WHERE c.id>0`
const leadersFrom = ` FROM club_org o JOIN club_role r ON r.id=o.role_id
 JOIN member m ON m.id=o.member_id JOIN mediafile a ON a.id=m.media_id
 JOIN club source ON source.id=o.club_id WHERE r.role_clearance=2 AND source.id>0 AND `
const leaderFields = `'membership_id',o.id,'club_id',source.id,'id',m.id,'name',coalesce(m.name,''),
 'vk_url',coalesce(m.vk,''),'tg_url',coalesce(m.telegram,''),'spec',r.role_spec,
 'image',json_build_object('id',a.id,'name',coalesce(a.name,''),'key',$1::text||'/'||a.key)`

func (s *call) clubs() error {
	query := `SELECT ` + clubFields + `,coalesce((SELECT json_agg(json_build_object(
 'membership_id',o.id,'club_id',source.id,'id',m.id,'name',coalesce(m.name,''),'spec',r.role_name) ORDER BY o.id)
 ` + leadersFrom + `source.id=c.id),'[]') AS orgs` + clubFrom
	args := []any{s.cfg.ImageBucket}
	if name := s.r.PathValue("name"); name != "" {
		query += " AND strpos(lower(c.name),lower($2))>0"
		args = append(args, name)
	}
	if kind := s.r.PathValue("type"); kind != "" {
		query += " AND lower(c.type)=lower($2)"
		args = append(args, kind)
	}
	return s.list("clubs", query+" ORDER BY c.id", args...)
}
func (s *call) club() error {
	fields := clubFields + `,coalesce(c.description,'') AS description,coalesce(c.parent_id,0) AS parent_id,c.revision`
	if strings.Contains(s.r.Pattern, "/clubs/members/") {
		fields = "c.id"
	}
	return s.detail(`SELECT `+fields+`,
 coalesce((SELECT json_agg(json_build_object(`+leaderFields+`,'role_name',r.role_name) ORDER BY o.id)`+leadersFrom+`source.id=c.id),'[]') AS main_orgs,
 coalesce((SELECT json_agg(json_build_object(`+leaderFields+`,'sub_club_name',source.name) ORDER BY source.id,o.id)`+leadersFrom+`source.parent_id=c.id),'[]') AS sub_orgs
 `+clubFrom+` AND c.id=$2`, s.cfg.ImageBucket, s.id)
}

type organizer struct {
	ID     *int   `json:"membership_id" input:"optional"`
	Member int    `json:"member_id"`
	Role   string `json:"role_name"`
	Spec   string `json:"role_spec"`
}

func (o *organizer) UnmarshalJSON(data []byte) error {
	type fields organizer
	return decode(data, (*fields)(o))
}

type clubInput struct {
	Name        string      `json:"name"`
	Short       string      `json:"short_name"`
	Description string      `json:"description"`
	Summary     string      `json:"short_description"`
	Kind        string      `json:"type"`
	Logo        int         `json:"logo_id"`
	VK          string      `json:"vk_url"`
	TG          string      `json:"tg_url"`
	Parent      int         `json:"parent_id"`
	Leaders     []organizer `json:"orgs"`
}

func (s *call) editClub() error {
	if s.r.Method == "DELETE" {
		return s.write(admin, s.deleteClub)
	}
	var b clubInput
	if err := s.decode(&b); err != nil {
		return err
	}
	if b.Parent < 0 || b.Logo <= 0 || !present(b.Name) || len(b.Leaders) > 200 {
		return invalid
	}
	for _, o := range b.Leaders {
		if o.Member <= 0 || !present(o.Role) {
			return invalid
		}
	}
	p := admin
	if s.id > 0 {
		p = ownClub
	}
	return s.write(p, func() error {
		args := []any{b.Name, b.Short, b.Description, b.Summary, b.Kind, b.Logo, b.VK, b.TG, b.Parent}
		if s.id == 0 {
			err := s.db.QueryRow(s.ctx, `INSERT INTO club(name,short_name,description,short_description,type,logo,vk_url,tg_url,parent_id)
    VALUES($1,$2,$3,$4,$5,$6,$7,$8,nullif($9,0)) RETURNING id`, args...).Scan(&s.id)
			if err != nil {
				return err
			}
			s.status = 201
			s.response = object{"id": s.id}
		} else {
			if err := s.club(); err != nil {
				return err
			}
			if err := s.checkParent(b.Parent); err != nil {
				return err
			}
			err := s.exec(`UPDATE club SET name=$1,short_name=$2,description=$3,short_description=$4,type=$5,logo=$6,vk_url=$7,tg_url=$8,
    parent_id=CASE WHEN coalesce(parent_id,0)=$9 THEN parent_id ELSE nullif($9,0) END,revision=revision+1 WHERE id=$10`, append(args, s.id)...)
			if err != nil {
				return err
			}
		}
		return s.syncLeaders(b.Leaders)
	})
}

func (s *call) checkParent(parent int) error {
	var old int
	if err := s.db.QueryRow(s.ctx, `SELECT coalesce(parent_id,0) FROM club WHERE id=$1`, s.id).Scan(&old); err != nil {
		return err
	}
	if old == parent {
		return nil
	}
	if !s.actor.Admin {
		return forbidden
	}
	if parent == 0 {
		return nil
	}
	var cycle bool
	err := s.db.QueryRow(s.ctx, `WITH RECURSIVE ancestors AS (SELECT id,parent_id FROM club WHERE id=$1
 UNION SELECT c.id,c.parent_id FROM club c JOIN ancestors a ON a.parent_id=c.id)
 SELECT EXISTS(SELECT 1 FROM ancestors WHERE id=$2)`, parent, s.id).Scan(&cycle)
	if err != nil {
		return err
	}
	if cycle {
		return problem{409, "club_cycle"}
	}
	return nil
}

type membership struct {
	ID, Member int
	Role, Spec string
}

// Diff only clearance-2 assignments. A role row can be shared, never edit it in place.
func (s *call) syncLeaders(next []organizer) error {
	rows, err := s.db.Query(s.ctx, `SELECT o.id,o.member_id,r.role_name,r.role_spec FROM club_org o
 JOIN club_role r ON r.id=o.role_id WHERE o.club_id=$1 AND r.role_clearance=2 ORDER BY o.id`, s.id)
	if err != nil {
		return err
	}
	old, err := pgx.CollectRows(rows, pgx.RowToStructByPos[membership])
	if err != nil {
		return err
	}
	keep := make(map[int]bool)
	explicit := make(map[int]bool)
	for _, n := range next {
		if n.ID != nil {
			if *n.ID < 1 || explicit[*n.ID] {
				return invalid
			}
			explicit[*n.ID] = true
		}
	}
	for _, n := range next {
		var match membership
		for _, o := range old {
			if keep[o.ID] || n.Member != o.Member {
				continue
			}
			if (n.ID != nil && *n.ID == o.ID) || (n.ID == nil && !explicit[o.ID] && n.Role == o.Role && n.Spec == o.Spec) {
				match = o
				break
			}
		}
		if n.ID != nil && match.ID == 0 {
			return conflict
		}
		if match.ID != 0 {
			keep[match.ID] = true
			if match.Role == n.Role && match.Spec == n.Spec {
				continue
			}
		}
		var role int
		if e := s.db.QueryRow(s.ctx, `INSERT INTO club_role(role_name,role_spec,role_clearance) VALUES($1,$2,2) RETURNING id`, n.Role, n.Spec).Scan(&role); e != nil {
			return e
		}
		if match.ID == 0 {
			err = s.exec(`INSERT INTO club_org(club_id,member_id,role_id) VALUES($1,$2,$3)`, s.id, n.Member, role)
		} else {
			err = s.exec(`UPDATE club_org SET role_id=$1 WHERE id=$2 AND club_id=$3`, role, match.ID, s.id)
		}
		if err != nil {
			return err
		}
	}
	for _, o := range old {
		if !keep[o.ID] {
			if err = s.exec(`DELETE FROM club_org WHERE id=$1 AND club_id=$2`, o.ID, s.id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *call) deleteClub() error {
	if err := s.club(); err != nil {
		return err
	}
	if err := s.syncLeaders(nil); err != nil {
		return err
	}
	if _, err := s.db.Exec(s.ctx, `DELETE FROM club_photo WHERE club_id=$1`, s.id); err != nil {
		return err
	}
	// Remaining dependencies are protected by FK. Roll back including leadership and photos.
	return s.exec(`DELETE FROM club WHERE id=$1 AND id>0`, s.id)
}

func (s *call) album() error {
	return s.detail(`SELECT c.id,c.album_revision AS revision,coalesce((SELECT json_agg(
 json_build_object('id',i.id,'name',coalesce(i.name,''),'key',$1::text||'/'||i.key,'ref_number',coalesce(p.ref_num,0))
 ORDER BY coalesce(p.ref_num,0),i.id)
 FROM club_photo p JOIN mediafile i ON p.media_id=i.id WHERE p.club_id=c.id),'[]') AS media
 FROM club c WHERE c.id=$2`, s.cfg.ImageBucket, s.id)
}

type photoInput struct {
	Media int `json:"media_id"`
	Rank  int `json:"ref_number"`
}

func (p *photoInput) UnmarshalJSON(data []byte) error {
	type fields photoInput
	return decode(data, (*fields)(p))
}

func (s *call) editAlbum() error {
	var b struct {
		Photos []photoInput `json:"photos"`
	}
	var del struct {
		Photo int `json:"photo_id"`
	}
	if s.r.Method == "DELETE" {
		if err := s.decode(&del); err != nil {
			return err
		}
		if del.Photo <= 0 {
			return invalid
		}
	} else {
		if err := s.decode(&b); err != nil {
			return err
		}
		if len(b.Photos) > 1000 || s.r.Method == "POST" && len(b.Photos) == 0 {
			return invalid
		}
		for _, f := range b.Photos {
			if f.Media <= 0 || f.Rank < 0 {
				return invalid
			}
		}
	}
	return s.write(ownClub, func() error {
		if err := s.album(); err != nil {
			return err
		}
		switch s.r.Method {
		case "PUT":
			if _, err := s.db.Exec(s.ctx, `DELETE FROM club_photo WHERE club_id=$1`, s.id); err != nil {
				return err
			}
		case "DELETE":
			if err := s.exec(`DELETE FROM club_photo WHERE club_id=$1 AND media_id=$2`, s.id, del.Photo); err != nil {
				return err
			}
		}
		for _, f := range b.Photos {
			if err := s.exec(`INSERT INTO club_photo(club_id,media_id,ref_num) VALUES($1,$2,$3)`, s.id, f.Media, f.Rank); err != nil {
				return err
			}
		}
		return s.exec(`UPDATE club SET album_revision=album_revision+1 WHERE id=$1`, s.id)
	})
}
