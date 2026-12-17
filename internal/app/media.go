package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
)

type objectStore interface {
	PutObject(context.Context, string, string, io.Reader, int64, minio.PutObjectOptions) (minio.UploadInfo, error)
	StatObject(context.Context, string, string, minio.StatObjectOptions) (minio.ObjectInfo, error)
}

const (
	imageLimit    = 10 << 20
	videoLimit    = 100 << 20
	documentLimit = 15 << 20
)

type upload struct {
	bucket, name, key string
}

func (s *call) acquireUpload() error {
	select {
	case s.uploads <- struct{}{}:
		return nil
	default:
		return busy
	}
}
func (s *call) releaseUpload() { <-s.uploads }

func contentType(name string, header []byte, limit int64) (string, error) {
	if !present(name) || !utf8.ValidString(name) || len(name) > 1024 || strings.ContainsAny(name, "/\\\r\n") {
		return "", invalid
	}
	mime := http.DetectContentType(header)
	ext := strings.ToLower(path.Ext(name))
	switch limit {
	case imageLimit:
		if (mime == "image/jpeg" && (ext == ".jpg" || ext == ".jpeg")) ||
			(mime == "image/png" && ext == ".png") || (mime == "image/gif" && ext == ".gif") || (mime == "image/webp" && ext == ".webp") {
			return mime, nil
		}
	case documentLimit:
		if mime == "application/pdf" && ext == ".pdf" {
			return mime, nil
		}
	case videoLimit:
		if mime == "video/mp4" && ext == ".mp4" {
			return mime, nil
		}
	}
	return "", unsupported
}

// Reserve first, upload immutable bytes, then bind and release inside one SQL transaction.
// Neither failure handling nor background work can physically delete any object.
func (s *call) stage(bucket, name string, src io.ReadSeeker, size, limit int64) (upload, error) {
	if size > limit {
		return upload{}, oversized
	}
	if size < 1 {
		return upload{}, invalid
	}
	header, err := io.ReadAll(io.LimitReader(src, 512))
	if err != nil {
		return upload{}, err
	}
	mime, err := contentType(name, header, limit)
	if err != nil {
		return upload{}, err
	}
	if _, err = src.Seek(0, io.SeekStart); err != nil {
		return upload{}, err
	}
	key := rand.Text() + strings.ToLower(path.Ext(name))
	if err = s.exec(`INSERT INTO upload_reservation(bucket,object_key) VALUES($1,$2)`, bucket, key); err != nil {
		return upload{}, err
	}
	opts := minio.PutObjectOptions{ContentType: mime, DisableMultipart: true}
	opts.SetMatchETagExcept("*")
	if _, err = s.objects.PutObject(s.ctx, bucket, key, src, size, opts); err != nil {
		return upload{}, unavailable
	}
	info, err := s.objects.StatObject(s.ctx, bucket, key, minio.StatObjectOptions{})
	if err != nil || info.Size != size {
		return upload{}, unavailable
	}
	return upload{bucket, name, key}, nil
}

func (s *call) bind(item upload, p permission, fn func() error) error {
	return s.write(p, func() error {
		if err := fn(); err != nil {
			return err
		}
		return s.exec(`DELETE FROM upload_reservation WHERE bucket=$1 AND object_key=$2`, item.bucket, item.key)
	})
}

func (s *call) multipart(bucket string, limit int64) (upload, error) {
	s.r.Body = http.MaxBytesReader(s.w, s.r.Body, limit+(64<<10))
	if err := s.r.ParseMultipartForm(1 << 20); err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) || errors.Is(err, multipart.ErrMessageTooLarge) {
			return upload{}, oversized
		}
		return upload{}, invalid
	}
	form := s.r.MultipartForm
	defer func() { _ = form.RemoveAll() }()
	if len(form.Value) != 1 || len(form.Value["name"]) != 1 || len(form.File) != 1 || len(form.File["data"]) != 1 {
		return upload{}, invalid
	}
	f := form.File["data"][0]
	src, err := f.Open()
	if err != nil {
		return upload{}, err
	}
	defer src.Close()
	return s.stage(bucket, form.Value["name"][0], src, f.Size, limit)
}

func (s *call) imageRow(item upload) (int, error) {
	var id int
	err := s.db.QueryRow(s.ctx, `INSERT INTO mediafile(name,key) VALUES($1,$2) RETURNING id`, item.name, item.key).Scan(&id)
	return id, err
}

func (s *call) uploadImage() error {
	if err := s.acquireUpload(); err != nil {
		return err
	}
	defer s.releaseUpload()
	item, err := s.multipart(s.cfg.ImageBucket, imageLimit)
	if err != nil {
		return err
	}
	p := admin
	if strings.Contains(s.r.Pattern, "/media/private/") {
		p = leader
	}
	return s.bind(item, p, func() error {
		id, err := s.imageRow(item)
		if err != nil {
			return err
		}
		s.status = 201
		s.response = object{"id": id, "key": item.key}
		return nil
	})
}

func (s *call) defaults() error {
	query := `SELECT d.id AS default_id,i.id,coalesce(i.name,'') AS name,$1::text||'/'||i.key AS key
 FROM default_media d JOIN mediafile i ON i.id=d.media_id`
	if s.id > 0 {
		return s.detail(query+" WHERE d.id=$2", s.cfg.ImageBucket, s.id)
	}
	return s.list("media", query+" ORDER BY d.id", s.cfg.ImageBucket)
}

func (s *call) editDefault() error {
	if s.r.Method == "DELETE" {
		return s.write(admin, func() error {
			if err := s.exec(`DELETE FROM default_media WHERE id=$1`, s.id); err != nil {
				return err
			}
			var anyDefault bool
			if err := s.db.QueryRow(s.ctx, `SELECT EXISTS(SELECT 1 FROM default_media)`).Scan(&anyDefault); err != nil {
				return err
			}
			if !anyDefault {
				return problem{409, "last_default"}
			}
			return nil
		})
	}
	if err := s.acquireUpload(); err != nil {
		return err
	}
	defer s.releaseUpload()
	var b struct {
		Name string `json:"name"`
		Data []byte `json:"data"`
	}
	if err := s.decodeSize(&b, 14<<20); err != nil {
		return err
	}
	item, err := s.stage(s.cfg.ImageBucket, b.Name, bytes.NewReader(b.Data), int64(len(b.Data)), imageLimit)
	if err != nil {
		return err
	}
	return s.bind(item, admin, func() error {
		id, e := s.imageRow(item)
		if e != nil {
			return e
		}
		if s.id == 0 {
			e = s.db.QueryRow(s.ctx, `INSERT INTO default_media(media_id) VALUES($1) RETURNING id`, id).Scan(&s.id)
			s.status = 201
		} else {
			e = s.exec(`UPDATE default_media SET media_id=$1 WHERE id=$2`, id, s.id)
		}
		if e != nil {
			return e
		}
		// Keep the V0 response's inverted media_id for compatibility. Use default_id for mutations.
		s.response = object{"id": id, "default_id": s.id, "media_id": s.id, "key": item.key}
		return nil
	})
}

func (s *call) video() error {
	var id int
	var name, key string
	err := s.db.QueryRow(s.ctx, `SELECT id,coalesce(name,''),key FROM main_video WHERE club_id=0 AND current`).Scan(&id, &name, &key)
	if err != nil {
		return err
	}
	s.response = object{"id": id, "name": name, "key": s.cfg.VideoBucket + "/" + key, "current": true, "club_id": 0}
	return nil
}
func (s *call) uploadVideo() error {
	if err := s.acquireUpload(); err != nil {
		return err
	}
	defer s.releaseUpload()
	item, err := s.multipart(s.cfg.VideoBucket, videoLimit)
	if err != nil {
		return err
	}
	return s.bind(item, admin, func() error {
		if _, e := s.db.Exec(s.ctx, `UPDATE main_video SET current=false WHERE club_id=0 AND current`); e != nil {
			return e
		}
		if e := s.exec(`INSERT INTO main_video(name,key,club_id,current) VALUES($1,$2,0,true)`, item.name, item.key); e != nil {
			return e
		}
		return s.video()
	})
}
