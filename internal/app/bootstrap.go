package app

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"time"

	"github.com/minio/minio-go/v7"
)

func (s *call) ready() error {
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	var key string
	err := s.db.QueryRow(ctx, `SELECT i.key FROM default_media d JOIN mediafile i ON i.id=d.media_id
  WHERE i.id>0 AND EXISTS(SELECT 1 FROM club WHERE id=0 AND album_revision>0)
  AND EXISTS(SELECT 1 FROM member WHERE is_admin AND id>0)
  AND to_regclass('app_session') IS NOT NULL AND to_regclass('upload_reservation') IS NOT NULL
  ORDER BY d.id LIMIT 1`).Scan(&key)
	if err != nil || key == "" {
		return unavailable
	}
	info, err := s.objects.StatObject(ctx, s.cfg.ImageBucket, key, minio.StatObjectOptions{})
	if err != nil || info.Size <= 0 {
		return unavailable
	}
	return nil
}

func (s *call) empty() (bool, error) {
	var empty bool
	err := s.db.QueryRow(s.ctx, `SELECT NOT EXISTS(SELECT 1 FROM member)
 AND NOT EXISTS(SELECT 1 FROM club) AND NOT EXISTS(SELECT 1 FROM default_media)
 AND NOT EXISTS(SELECT 1 FROM mediafile) AND NOT EXISTS(SELECT 1 FROM category)
 AND NOT EXISTS(SELECT 1 FROM club_role) AND NOT EXISTS(SELECT 1 FROM event_member_role)`).Scan(&empty)
	return empty, err
}

func placeholder() ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := range 96 {
		for x := range 96 {
			col := color.RGBA{35, 70, 146, 255}
			if (x-48)*(x-48)+(y-34)*(y-34) < 196 || (x-48)*(x-48)+(y-88)*(y-88) < 961 {
				col = color.RGBA{233, 240, 255, 255}
			}
			img.SetRGBA(x, y, col)
		}
	}
	var b bytes.Buffer
	err := png.Encode(&b, img)
	return b.Bytes(), err
}

// Bootstrap is a CLI-only operation. It never grants rights or changes a password on an existing DB.
func (a *API) Bootstrap(ctx context.Context, login, password string) error {
	s := &call{API: a, ctx: ctx, db: a.pool}
	empty, err := s.empty()
	if err != nil {
		return err
	}
	if !empty {
		return s.ready()
	}
	if !present(login) || len(login) > 255 {
		return invalid
	}
	hash, err := newPassword(password)
	if err != nil {
		return err
	}
	data, err := placeholder()
	if err != nil {
		return err
	}
	item, err := s.stage(a.cfg.ImageBucket, "avatar.png", bytes.NewReader(data), int64(len(data)), imageLimit)
	if err != nil {
		return err
	}
	return s.bind(item, public, func() error {
		empty, err := s.empty()
		if err != nil {
			return err
		}
		if !empty {
			return conflict
		}
		mid, err := s.imageRow(item)
		if err != nil {
			return err
		}
		if err = s.exec(`INSERT INTO default_media(media_id) VALUES($1)`, mid); err != nil {
			return err
		}
		if err = s.exec(`INSERT INTO club(id,name,logo) VALUES(0,'Студсовет',$1)`, mid); err != nil {
			return err
		}
		return s.exec(`INSERT INTO member(login,hash_password,media_id,name,is_admin) VALUES($1,$2,$3,'Администратор',true)`, login, hash, mid)
	})
}
