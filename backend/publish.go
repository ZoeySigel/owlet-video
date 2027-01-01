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

	domainvideo "github.com/ZoeySigel/owlet-video/backend/internal/domain/video"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	publishKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)
	tagPattern        = regexp.MustCompile(`#[\p{L}\p{N}_]{1,60}`)
	errMissingCover   = errors.New("cover_not_found")
	errMissingUpload  = errors.New("upload_missing")
	errMediaStorage   = errors.New("storage_error")
)

// Preserve case-sensitive keys even on case-insensitive MySQL collations.
// NULL keeps unkeyed clients out of the (author_id, idempotency_key) constraint.
func publicationKey(values []string) (*string, bool) {
	if len(values) == 0 {
		return nil, true
	}
	if len(values) != 1 || len(values[0]) > domainvideo.MaxIdempotencyKeyLength || !publishKeyPattern.MatchString(values[0]) {
		return nil, false
	}
	key := "upload:v1:" + shaHex(values[0])
	return &key, true
}

func (a *App) publishVideo(c *gin.Context) {
	var body struct{ UploadID, Title, Description, CoverID, UploadBackend string }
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
	key, ok := publicationKey(c.Request.Header.Values("Idempotency-Key"))
	if !ok {
		errorJSON(c, 400, "invalid_idempotency_key")
		return
	}
	v := Video{UserID: currentID(c), Title: strings.TrimSpace(body.Title), Description: body.Description}
	if body.UploadBackend == "object" {
		if a.objects == nil {
			errorJSON(c, 503, "object_storage_unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
		defer cancel()
		created, err := a.publishObjectVideo(ctx, body.UploadID, body.CoverID, key, &v)
		a.publicationResponse(c, created, v, err)
		return
	}
	if body.UploadBackend != "" && body.UploadBackend != "local" {
		errorJSON(c, 400, "invalid_upload")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	created, err := a.publishUpload(ctx, body.UploadID, body.CoverID, key, &v)
	a.publicationResponse(c, created, v, err)
}

func (a *App) publicationResponse(c *gin.Context, created bool, v Video, err error) {
	var invalid uploadRequestError
	switch {
	case errors.As(err, &invalid):
		errorJSON(c, invalid.status, invalid.code)
	case errors.Is(err, gorm.ErrRecordNotFound):
		errorJSON(c, 404, "upload_not_found")
	case errors.Is(err, domainvideo.ErrDuplicateIdempotencyKey):
		errorJSON(c, 409, "idempotency_conflict")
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
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		c.JSON(status, v)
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

// Only replay a visible publication matching this upload and its current
// metadata. A moderator's edit must never be overwritten by a stale request.
func replayPublication(tx *gorm.DB, key string, v *Video) error {
	var saved Video
	err := tx.Table("video AS src").Select("v.*").
		Joins("JOIN videos AS v ON v.id = src.id").
		Where("src.author_id = ? AND src.idempotency_key = ?", v.UserID, key).
		Take(&saved).Error
	if err != nil {
		return err
	}
	if saved.FilePath != v.FilePath || saved.Title != v.Title || saved.Description != v.Description || saved.CoverPath != v.CoverPath {
		return domainvideo.ErrDuplicateIdempotencyKey
	}
	*v = saved
	return nil
}

// The upload row is also the publication lock, shared by cleanup and completion.
// Do the database writes before linking files so a failed outbox insert never
// consumes the cover or video. The sources stay intact until COMMIT succeeds.
func (a *App) publishUpload(ctx context.Context, id, coverID string, key *string, v *Video) (bool, error) {
	var files []mediaLink
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		u, err := lockPublishUpload(tx, id, v.UserID)
		if err != nil {
			return err
		}
		if !u.Completed || (u.Published && key == nil) {
			return gorm.ErrRecordNotFound
		}
		v.FilePath = "videos/" + u.ID + ".mp4"
		if coverID != "" {
			v.CoverPath = "covers/" + coverID
		}
		// The previous owner of this lock may already have committed and
		// removed both sources. Replay before touching the filesystem.
		if u.Published {
			return replayPublication(tx, *key, v)
		}
		info, err := pendingFile(a.cfg.DataDir, u.StoredPath)
		if err != nil || info.Size() != u.Size {
			return errMissingUpload
		}
		root := a.cfg.DataDir
		v.Size = u.Size
		v.PublishedAt = time.Now()
		files = []mediaLink{{u.StoredPath, filepath.Join(root, "media", filepath.FromSlash(v.FilePath))}}
		if coverID != "" {
			src := filepath.Join(root, coverDir(v.UserID), coverID)
			if info, err := os.Lstat(src); err != nil || !info.Mode().IsRegular() {
				return errMissingCover
			}
			files = append(files, mediaLink{src, filepath.Join(root, "media", filepath.FromSlash(v.CoverPath))})
		}
		if err := a.insertPublication(tx, v, key); err != nil {
			return err
		}
		if err := tx.Model(&u).Update("published", true).Error; err != nil {
			return err
		}
		return linkMedia(files)
	})
	if err != nil {
		return false, err
	}
	for _, f := range files {
		if err := os.Remove(f.source); err != nil && !os.IsNotExist(err) {
			log.Printf("cleanup published upload %s: %v", id, err)
		}
	}
	return len(files) != 0, nil
}

// The publication and its event always commit in the same transaction,
// irrespective of where the media bytes live.
func (a *App) insertPublication(tx *gorm.DB, v *Video, key *string) error {
	if err := a.createCoreVideo(tx, v, key); err != nil {
		return err
	}
	if tags := videoTags(*v); len(tags) > 0 {
		if err := tx.Create(&tags).Error; err != nil {
			return err
		}
	}
	return enqueueVideo(tx, v.ID, v.UserID)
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
