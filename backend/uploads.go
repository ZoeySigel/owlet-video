package main

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	chunkSize    int64 = 5 << 20
	maxVideoSize int64 = 200 << 20
	diskReserve        = 8 << 30
	uploadTTL          = 24 * time.Hour
)

var (
	errMediaCapacity = errors.New("media_capacity_reached")
	errDiskSpace     = errors.New("disk_space_low")
	errDirectUpload  = errors.New("direct_upload_required")
	errCompleted     = errors.New("already_completed")
	errUploadExpired = errors.New("upload_expired")
)

// Read state from the primary key, never from a cache that an older chunk
// request can repopulate after completion or publication.
func (a *App) uploadFor(c *gin.Context) (Upload, bool) {
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		errorJSON(c, 400, "invalid_upload")
		return Upload{}, false
	}
	var row struct {
		Upload
		CheckedAt time.Time
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	err := a.db.WithContext(ctx).Model(&Upload{}).Select("uploads.*, UTC_TIMESTAMP(3) AS checked_at").
		Where("id = ? AND user_id = ?", id, currentID(c)).Take(&row).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		errorJSON(c, 404, "upload_not_found")
	case err != nil:
		errorJSON(c, 503, "upload_unavailable")
	case !row.CreatedAt.After(row.CheckedAt.Add(-uploadTTL)):
		errorJSON(c, 410, errUploadExpired.Error())
	default:
		return row.Upload, true
	}
	return Upload{}, false
}

func (a *App) initUpload(c *gin.Context) {
	var body struct {
		MD5    string `json:"md5"`
		Size   int64  `json:"size"`
		Chunks int    `json:"chunks"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if c.ShouldBindJSON(&body) != nil || body.Size < 1 || body.Size > maxVideoSize || body.Chunks != int((body.Size+chunkSize-1)/chunkSize) || len(body.MD5) != 32 {
		errorJSON(c, 400, "invalid_upload")
		return
	}
	if _, err := hex.DecodeString(body.MD5); err != nil {
		errorJSON(c, 400, "invalid_md5")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	u := Upload{UserID: currentID(c), FileMD5: strings.ToLower(body.MD5), Size: body.Size, Chunks: body.Chunks}
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Acquire the site-wide lock before the first consistent read. A
		// REPEATABLE READ snapshot taken while waiting could miss a new grant.
		if err := lockMediaCapacity(tx, clause.LockingStrengthUpdate); err != nil {
			return err
		}
		now, err := uploadTime(tx)
		if err != nil {
			return err
		}
		cutoff := now.Add(-uploadTTL)
		var existing Upload
		err = tx.Where("user_id = ? AND file_md5 = ? AND size = ? AND chunks = ? AND published = ? AND created_at > ?", u.UserID, u.FileMD5, u.Size, u.Chunks, false, cutoff).Order("created_at DESC").Take(&existing).Error
		if err == nil {
			u = existing
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if a.directObjectUploadEnabled(c) {
			return errDirectUpload
		}
		if err := a.checkUploadCapacity(tx, now, u.Size); err != nil {
			return err
		}
		if free, err := freeBytes(a.cfg.DataDir); err == nil && free < uint64(diskReserve+u.Size) {
			return errDiskSpace
		}
		u.CreatedAt = now
		u.ID = uuid.NewString()
		return tx.Create(&u).Error
	})
	switch {
	case errors.Is(err, errDirectUpload):
		errorJSON(c, 409, err.Error())
	case errors.Is(err, errMediaCapacity), errors.Is(err, errDiskSpace):
		errorJSON(c, 507, err.Error())
	case err != nil:
		errorJSON(c, 500, "upload_init_failed")
	default:
		c.JSON(201, gin.H{"id": u.ID, "chunkSize": chunkSize})
	}
}

func (a *App) uploadStatus(c *gin.Context) {
	u, ok := a.uploadFor(c)
	if !ok {
		return
	}
	uploaded := []int{}
	if !u.Completed {
		for i := 0; i < u.Chunks; i++ {
			info, err := os.Lstat(u.chunkPath(a.cfg.DataDir, i))
			if err != nil && !os.IsNotExist(err) {
				errorJSON(c, 500, "storage_error")
				return
			}
			if err == nil && info.Mode().IsRegular() && info.Size() == u.chunkBytes(i) {
				uploaded = append(uploaded, i)
			}
		}
	}
	c.JSON(200, gin.H{"uploaded": uploaded, "completed": u.Completed, "published": u.Published})
}

// lockUpload serializes only the final filesystem changes. Body streaming and
// hashing happen outside the transaction, including parallel chunk requests.
func lockUpload(tx *gorm.DB, id string, uid uint) (Upload, error) {
	var u Upload
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND user_id = ?", id, uid).Take(&u).Error
	return u, err
}

func (a *App) uploadChunk(c *gin.Context) {
	u, ok := a.uploadFor(c)
	if !ok {
		return
	}
	if u.Completed {
		errorJSON(c, 409, errCompleted.Error())
		return
	}
	i, err := strconv.Atoi(c.Param("index"))
	if err != nil || i < 0 || i >= u.Chunks {
		errorJSON(c, 400, "invalid_chunk")
		return
	}
	expected := u.chunkBytes(i)
	if c.Request.ContentLength != expected {
		errorJSON(c, 400, "chunk_size_mismatch")
		return
	}
	root := a.cfg.DataDir
	path, err := stageChunk(root, c.Request.Body, expected, c.GetHeader("X-Chunk-MD5"))
	if err != nil {
		if errors.Is(err, errChunkChecksum) {
			errorJSON(c, 400, err.Error())
		} else {
			errorJSON(c, 500, "storage_error")
		}
		return
	}
	defer os.Remove(path)
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := lockActiveUpload(tx, u.ID, u.UserID)
		if err != nil {
			return err
		}
		if current.Completed {
			return errCompleted
		}
		dest := u.chunkPath(root, i)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		return os.Rename(path, dest)
	})
	switch {
	case errors.Is(err, errUploadExpired):
		errorJSON(c, 410, err.Error())
	case errors.Is(err, errCompleted):
		errorJSON(c, 409, err.Error())
	case err != nil:
		errorJSON(c, 500, "storage_error")
	default:
		c.JSON(200, gin.H{"ok": true})
	}
}

func (a *App) completeUpload(c *gin.Context) {
	u, ok := a.uploadFor(c)
	if !ok {
		return
	}
	if u.Completed {
		c.JSON(200, gin.H{"id": u.ID})
		return
	}
	root := a.cfg.DataDir
	path, err := assembleUpload(c.Request.Context(), root, u)
	if err != nil {
		switch {
		case errors.Is(err, errMissingChunk):
			// Another completion may have committed and removed the parts.
			if current, ok := a.uploadFor(c); ok {
				if current.Completed {
					c.JSON(200, gin.H{"id": u.ID})
				} else {
					errorJSON(c, 409, err.Error())
				}
			}
		case errors.Is(err, errFileChecksum), errors.Is(err, errMP4):
			errorJSON(c, 400, err.Error())
		default:
			errorJSON(c, 500, "storage_error")
		}
		return
	}
	defer os.Remove(path)
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := lockActiveUpload(tx, u.ID, u.UserID)
		if err != nil || current.Completed {
			return err
		}
		dest := filepath.Join(root, "tmp", u.ID+".mp4")
		if err := os.Rename(path, dest); err != nil {
			return err
		}
		return tx.Model(&current).Updates(map[string]any{"completed": true, "stored_path": dest}).Error
	})
	if errors.Is(err, errUploadExpired) {
		errorJSON(c, 410, err.Error())
		return
	}
	if err != nil {
		errorJSON(c, 500, "upload_complete_failed")
		return
	}
	_ = os.RemoveAll(filepath.Join(root, "tmp", u.ID))
	c.JSON(200, gin.H{"id": u.ID})
}

func (a *App) cleanupUploads() error {
	var stale []Upload
	return a.db.Where("created_at < UTC_TIMESTAMP(3) - INTERVAL ? SECOND AND published = ?", int64(2*uploadTTL/time.Second), false).FindInBatches(&stale, 100, func(db *gorm.DB, _ int) error {
		for _, u := range stale {
			if err := db.Transaction(func(tx *gorm.DB) error {
				current, err := lockUpload(tx, u.ID, u.UserID)
				if errors.Is(err, gorm.ErrRecordNotFound) || current.Published {
					return nil
				}
				if err != nil {
					return err
				}
				if err := current.removeStaging(a.cfg.DataDir); err != nil {
					return err
				}
				return tx.Delete(&current).Error
			}); err != nil {
				return err
			}
		}
		return nil
	}).Error
}
