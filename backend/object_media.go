package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ObjectMedia struct {
	Key string `gorm:"column:media_key;size:300;primaryKey"`
}

func validMediaKey(key string) bool {
	if strings.ContainsAny(key, "\x00\r\n") || !fs.ValidPath(key) || strings.ContainsAny(key, "\\:") || len(key) > 300 {
		return false
	}
	kind, name, ok := strings.Cut(key, "/")
	if !ok || strings.Contains(name, "/") || strings.HasPrefix(name, ".") {
		return false
	}
	ext := strings.ToLower(path.Ext(name))
	switch kind {
	case "videos":
		return ext == ".mp4"
	case "avatars", "covers":
		return ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".webp"
	}
	return false
}

func (a *App) serveMedia(c *gin.Context) {
	key := strings.TrimPrefix(c.Param("key"), "/")
	if !validMediaKey(key) {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "no-referrer")
	if !a.cfg.ObjectStorage.ReadFirst && a.serveLocalMedia(c, key) {
		return
	}
	if a.objects != nil {
		ctx, cancel := context.WithTimeout(c.Request.Context(), a.cfg.defaults().DBTimeout)
		defer cancel()
		var media ObjectMedia
		err := a.db.WithContext(ctx).First(&media, "media_key = ?", key).Error
		if err == nil && media.Key == key {
			// Presigning alone cannot detect missing objects or an offline store.
			_, err = a.objects.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(objectMediaBucket), Key: aws.String(key)})
			var location string
			if err == nil {
				location, err = a.objects.presignRead(ctx, key, c.Request.Method == http.MethodHead)
			}
			if err == nil {
				c.Header("Cache-Control", "no-store")
				c.Redirect(http.StatusTemporaryRedirect, location)
				return
			}
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			if a.cfg.ObjectStorage.ReadFirst && a.serveLocalMedia(c, key) {
				return
			}
			c.Status(http.StatusServiceUnavailable)
			return
		}
	}
	if a.cfg.ObjectStorage.ReadFirst && a.serveLocalMedia(c, key) {
		return
	}
	c.Status(http.StatusNotFound)
}

func (a *App) serveLocalMedia(c *gin.Context, key string) bool {
	root, err := os.OpenRoot(filepath.Join(a.cfg.DataDir, "media"))
	if err != nil {
		return false
	}
	defer root.Close()
	f, err := root.Open(filepath.FromSlash(key))
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	c.Header("Content-Type", mediaContentType(key))
	http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), f)
	return true
}

func mediaContentType(key string) string {
	if strings.EqualFold(path.Ext(key), ".mp4") {
		return "video/mp4"
	}
	return mime.TypeByExtension(strings.ToLower(path.Ext(key)))
}

func registerObjectMedia(tx *gorm.DB, key string) error {
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ObjectMedia{Key: key}).Error
}

func (a *App) publishObjectVideo(ctx context.Context, id, coverID string, key *string, v *Video) (bool, error) {
	var created bool
	var coverSource string
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockMediaCapacity(tx, clause.LockingStrengthShare); err != nil {
			return err
		}
		var u ObjectUpload
		if err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).First(&u, "id = ? AND user_id = ?", id, v.UserID).Error; err != nil {
			return err
		}
		if !validMediaKey(u.MediaKey) || !strings.HasPrefix(u.MediaKey, "videos/") {
			return errMissingUpload
		}
		v.FilePath = u.MediaKey
		if coverID != "" {
			v.CoverPath = "covers/" + coverID
		}
		if u.State == objectPublished {
			if key != nil {
				return replayPublication(tx, *key, v)
			}
			// Production clients predating keyed publication confirm by upload ID.
			return tx.Where("id = ? AND user_id = ? AND file_path = ?", u.VideoID, v.UserID, u.MediaKey).Take(v).Error
		}
		now, err := uploadTime(tx)
		if err != nil {
			return err
		}
		if !u.ExpiresAt.After(now) {
			return errUploadExpired
		}
		if u.State != objectReady {
			return uploadRequestError{http.StatusConflict, "upload_not_ready"}
		}
		v.PublishedAt = now
		v.Size = u.Size
		if err := a.insertPublication(tx, v, key); err != nil {
			return err
		}
		if err := registerObjectMedia(tx, v.FilePath); err != nil {
			return err
		}
		if err := tx.Model(&u).Updates(map[string]any{"state": objectPublished, "video_id": v.ID}).Error; err != nil {
			return err
		}
		if coverID != "" {
			coverSource = filepath.Join(a.cfg.DataDir, coverDir(v.UserID), coverID)
			if err := registerObjectMedia(tx, v.CoverPath); err != nil {
				return err
			}
		}
		// The source stays private and intact through rollback. A retry uses the
		// same destination. Cleanup takes this row lock before removing an orphan.
		if err := a.objects.copyToMedia(ctx, u.key(), u.MediaKey); err != nil {
			return err
		}
		if coverSource != "" {
			f, err := os.Open(coverSource)
			if errors.Is(err, os.ErrNotExist) {
				return errMissingCover
			}
			if err != nil {
				return err
			}
			defer f.Close()
			if err := a.objects.importFile(ctx, v.CoverPath, f); err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if coverSource != "" {
		_ = os.Remove(coverSource)
	}
	return created, nil
}

func (s *objectStorage) importFile(ctx context.Context, key string, file *os.File) error {
	local := sha256.New()
	size, err := io.Copy(local, file)
	if err != nil {
		return err
	}
	_, err = s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(objectMediaBucket), Key: aws.String(key)})
	if code := objectErrorCode(err); code == "NotFound" || code == "NoSuchKey" || code == "404" {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(objectMediaBucket), Key: aws.String(key), Body: file, IfNoneMatch: aws.String("*"),
			ContentLength: aws.Int64(size), ContentType: aws.String(mediaContentType(key)),
		})
		if objectErrorCode(err) == "PreconditionFailed" {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	obj, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(objectMediaBucket), Key: aws.String(key)})
	if err != nil {
		return err
	}
	defer obj.Body.Close()
	remote := sha256.New()
	n, err := io.Copy(remote, io.LimitReader(obj.Body, size+1))
	if err != nil {
		return err
	}
	if n != size || !bytes.Equal(local.Sum(nil), remote.Sum(nil)) {
		return fmt.Errorf("size or SHA-256 mismatch for %s", key)
	}
	return nil
}
