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
	"strconv"
	"strings"
	"time"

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
	if !fs.ValidPath(key) || strings.ContainsAny(key, "\\:") || len(key) > 300 {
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
			var location string
			location, err = a.objects.presignRead(ctx, key, c.Request.Method == http.MethodHead)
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

func (a *App) publishObjectVideo(c *gin.Context, request publishVideoRequest) {
	if a.objects == nil {
		errorJSON(c, http.StatusServiceUnavailable, "object_storage_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	var upload ObjectUpload
	var video Video
	var coverSource string
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&upload, "id = ? AND user_id = ?", request.UploadID, currentID(c)).Error; err != nil {
			return err
		}
		if time.Now().After(upload.ExpiresAt) {
			return uploadRequestError{http.StatusGone, "upload_expired"}
		}
		if upload.State == objectPublished {
			return tx.First(&video, upload.VideoID).Error
		}
		if upload.State != objectReady {
			return uploadRequestError{http.StatusConflict, "upload_not_ready"}
		}
		coverKey := ""
		if request.CoverID != "" {
			coverKey = "covers/" + request.CoverID
			if !validMediaKey(coverKey) || filepath.Base(request.CoverID) != request.CoverID || len(request.CoverID) > 60 {
				return uploadRequestError{http.StatusBadRequest, "invalid_cover"}
			}
			coverSource = filepath.Join(a.cfg.DataDir, "tmp", "covers", strconv.FormatUint(uint64(currentID(c)), 10), request.CoverID)
			f, err := os.Open(coverSource)
			if errors.Is(err, os.ErrNotExist) {
				return uploadRequestError{http.StatusBadRequest, "cover_not_found"}
			}
			if err != nil {
				return err
			}
			defer f.Close()
			if err := a.objects.importFile(ctx, coverKey, f); err != nil {
				return err
			}
			if err := registerObjectMedia(tx, coverKey); err != nil {
				return err
			}
		}
		if err := a.objects.copyToMedia(ctx, upload.key(), upload.MediaKey); err != nil {
			return err
		}
		video = Video{UserID: currentID(c), Title: strings.TrimSpace(request.Title), Description: request.Description,
			FilePath: upload.MediaKey, CoverPath: coverKey, Size: upload.Size, PublishedAt: time.Now()}
		if err := registerObjectMedia(tx, video.FilePath); err != nil {
			return err
		}
		if err := a.storePublishedVideo(tx, &video); err != nil {
			return err
		}
		if err := tx.Model(&upload).Updates(map[string]any{"state": objectPublished, "video_id": video.ID}).Error; err != nil {
			return err
		}
		return enqueue(tx, "video.published", map[string]any{"videoId": video.ID, "userId": video.UserID})
	})
	if err != nil {
		objectUploadError(c, err)
		return
	}
	if coverSource != "" {
		_ = os.Remove(coverSource)
	}
	a.hydrateVideo(&video)
	c.JSON(http.StatusCreated, video)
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
