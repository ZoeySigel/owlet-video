package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	tagPattern       = regexp.MustCompile(`#[\p{L}\p{N}_]{1,60}`)
	errMissingCover  = errors.New("cover_not_found")
	errMissingUpload = errors.New("upload_missing")
	errMediaStorage  = errors.New("storage_error")
)

func (a *App) publishVideo(c *gin.Context) {
	var body struct{ UploadID, Title, Description, CoverID string }
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
	if c.ShouldBindJSON(&body) != nil || strings.TrimSpace(body.Title) == "" || utf8.RuneCountInString(body.Title) > 160 || utf8.RuneCountInString(body.Description) > 2000 {
		errorJSON(c, 400, "invalid_video")
		return
	}
	if _, err := uuid.Parse(body.UploadID); err != nil {
		errorJSON(c, 400, "invalid_upload")
		return
	}
	if body.CoverID != "" && !validCoverID(body.CoverID) {
		errorJSON(c, 400, "invalid_cover")
		return
	}
	v := Video{UserID: currentID(c), Title: strings.TrimSpace(body.Title), Description: body.Description}
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	err := a.publishUpload(ctx, body.UploadID, body.CoverID, &v)
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		errorJSON(c, 404, "upload_not_found")
	case errors.Is(err, errMissingUpload):
		errorJSON(c, 409, err.Error())
	case errors.Is(err, errMissingCover):
		errorJSON(c, 400, err.Error())
	case errors.Is(err, errUploadExpired):
		errorJSON(c, 410, err.Error())
	case errors.Is(err, errMediaStorage):
		errorJSON(c, 500, err.Error())
	case err != nil:
		errorJSON(c, 500, "publish_failed")
	default:
		a.hydrateVideo(&v)
		c.JSON(201, v)
	}
}

func validCoverID(name string) bool {
	ext := filepath.Ext(name)
	if ext != ".jpg" && ext != ".png" && ext != ".webp" {
		return false
	}
	id, err := uuid.Parse(strings.TrimSuffix(name, ext))
	return err == nil && name == id.String()+ext
}

func videoTags(v Video) []VideoTag {
	var tags []VideoTag
	seen := make(map[string]bool)
	for _, raw := range tagPattern.FindAllString(v.Title+" "+v.Description, -1) {
		tag := strings.ToLower(strings.TrimPrefix(raw, "#"))
		if !seen[tag] {
			seen[tag] = true
			tags = append(tags, VideoTag{VideoID: v.ID, Tag: tag})
		}
	}
	return tags
}

// The upload row is also the publication lock, shared by cleanup and completion.
// Do the database writes before linking files so a failed outbox insert never
// consumes the cover or video. The sources stay intact until COMMIT succeeds.
func (a *App) publishUpload(ctx context.Context, id, coverID string, v *Video) error {
	var files []mediaLink
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		u, err := lockPublishUpload(tx, id, v.UserID)
		if err != nil {
			return err
		}
		if !u.Completed || u.Published {
			return gorm.ErrRecordNotFound
		}
		info, err := pendingFile(a.cfg.DataDir, u.StoredPath)
		if err != nil || info.Size() != u.Size {
			return errMissingUpload
		}
		root := a.cfg.DataDir
		v.Size = u.Size
		v.PublishedAt = time.Now()
		v.FilePath = "videos/" + u.ID + ".mp4"
		files = []mediaLink{{u.StoredPath, filepath.Join(root, "media", filepath.FromSlash(v.FilePath))}}
		if coverID != "" {
			src := filepath.Join(root, coverDir(v.UserID), coverID)
			if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() {
				return errMissingCover
			}
			v.CoverPath = "covers/" + coverID
			files = append(files, mediaLink{src, filepath.Join(root, "media", filepath.FromSlash(v.CoverPath))})
		}
		if err := a.createCoreVideo(tx, v); err != nil {
			return err
		}
		if tags := videoTags(*v); len(tags) > 0 {
			if err := tx.Create(&tags).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&u).Update("published", true).Error; err != nil {
			return err
		}
		if err := enqueueVideo(tx, v.ID, v.UserID); err != nil {
			return err
		}
		return linkMedia(files)
	})
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(f.source); err != nil && !os.IsNotExist(err) {
			log.Printf("cleanup published upload %s: %v", id, err)
		}
	}
	return nil
}

type mediaLink struct{ source, destination string }

// Hard links expose complete files atomically without copying the payload or
// overwriting unrelated content. A crash or ambiguous commit leaves both paths;
// a retry may reuse a link only when it points to the exact staged file.
func linkMedia(files []mediaLink) error {
	var created []string
	for _, f := range files {
		err := os.MkdirAll(filepath.Dir(f.destination), 0750)
		if err == nil {
			err = os.Chmod(f.source, 0640)
		}
		if err == nil {
			err = os.Link(f.source, f.destination)
			if err == nil {
				created = append(created, f.destination)
			}
			if os.IsExist(err) {
				src, e1 := os.Lstat(f.source)
				dst, e2 := os.Lstat(f.destination)
				if e1 == nil && e2 == nil && os.SameFile(src, dst) {
					continue
				}
			}
		}
		if err != nil {
			for _, path := range created {
				_ = os.Remove(path)
			}
			log.Printf("link media: %v", err)
			return errMediaStorage
		}
	}
	return nil
}
