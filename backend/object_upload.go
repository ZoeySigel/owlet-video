package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	objectUploading = "uploading"
	objectChecking  = "checking"
	objectReady     = "ready"
	objectInvalid   = "invalid"
	objectPublished = "published"
	objectCancelled = "cancelled"
)

type ObjectUpload struct {
	ID          string    `gorm:"size:36;primaryKey"`
	UserID      uint      `gorm:"not null;index:idx_object_upload_owner"`
	FileMD5     string    `gorm:"size:32;not null;index:idx_object_upload_owner"`
	Size        int64     `gorm:"not null"`
	State       string    `gorm:"size:16;not null;index:idx_object_upload_verify"`
	MultipartID string    `gorm:"type:text;not null"`
	MediaKey    string    `gorm:"size:80;not null;uniqueIndex"`
	VideoID     uint      `gorm:"not null"`
	Failure     string    `gorm:"size:48;not null"`
	VerifyAfter time.Time `gorm:"not null;index:idx_object_upload_verify"`
	ExpiresAt   time.Time `gorm:"not null;index"`
}

func (u ObjectUpload) key() string { return "pending/" + u.ID + ".mp4" }

func (u ObjectUpload) partCount() int { return int((u.Size + chunkSize - 1) / chunkSize) }

func (u ObjectUpload) partSize(part int) int64 { return min(chunkSize, u.Size-int64(part-1)*chunkSize) }

type ObjectUploadBudget struct {
	ID uint `gorm:"primaryKey;autoIncrement:false"`
}

func initObjectSchema(db *gorm.DB) error {
	if err := db.AutoMigrate(&ObjectUpload{}, &ObjectUploadBudget{}, &ObjectMedia{}); err != nil {
		return err
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&ObjectUploadBudget{ID: 1}).Error
}

func checkObjectSchema(db *gorm.DB) error {
	var budget ObjectUploadBudget
	if err := db.First(&budget, 1).Error; err != nil {
		return fmt.Errorf("object storage budget: %w", err)
	}
	for _, model := range []any{&ObjectUpload{}, &ObjectMedia{}} {
		if err := db.Session(&gorm.Session{QueryFields: true}).Limit(1).Find(model).Error; err != nil {
			return fmt.Errorf("object storage schema: %w", err)
		}
	}
	return nil
}

type uploadRequestError struct {
	status int
	code   string
}

func (e uploadRequestError) Error() string { return e.code }

func objectUploadError(c *gin.Context, err error) {
	var invalid uploadRequestError
	switch {
	case errors.Is(err, errMediaCapacity):
		errorJSON(c, 507, errMediaCapacity.Error())
	case errors.As(err, &invalid):
		errorJSON(c, invalid.status, invalid.code)
	case errors.Is(err, gorm.ErrRecordNotFound):
		errorJSON(c, http.StatusNotFound, "upload_not_found")
	default:
		log.Printf("object upload %s: %v", c.FullPath(), err)
		errorJSON(c, http.StatusServiceUnavailable, "object_storage_unavailable")
	}
}

func (a *App) objectUploadRoutes(route *gin.RouterGroup) {
	if a.objects == nil {
		return
	}
	// Keep existing sessions and media usable after new session creation is disabled.
	route.GET("/object-uploads/:id", a.objectUploadStatus)
	route.POST("/s3/multipart", a.rateLimit("object_upload_create", 25, time.Minute), a.createObjectUpload)
	route.GET("/s3/multipart/:id", a.objectUploadParts)
	route.GET("/s3/multipart/:id/:part", a.rateLimit("object_upload_sign", 180, time.Minute), a.signObjectPart)
	route.POST("/s3/multipart/:id/complete", a.completeObjectUpload)
	route.DELETE("/s3/multipart/:id", a.cancelObjectUpload)
}

func (a *App) directObjectUploadEnabled(c *gin.Context) bool {
	if a.objects == nil || !a.cfg.ObjectStorage.DirectUpload {
		return false
	}
	pilot := a.cfg.ObjectStorage.PilotUserID
	if pilot == "" {
		return true
	}
	return strconv.FormatUint(uint64(a.optionalUser(c)), 10) == pilot
}

func (a *App) createObjectUpload(c *gin.Context) {
	var req struct {
		Metadata struct {
			Size string `json:"size"`
			MD5  string `json:"md5"`
		} `json:"metadata"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 8192)
	if c.ShouldBindJSON(&req) != nil {
		errorJSON(c, http.StatusBadRequest, "invalid_upload")
		return
	}
	size, sizeErr := strconv.ParseInt(req.Metadata.Size, 10, 64)
	hash := strings.ToLower(req.Metadata.MD5)
	if _, err := hex.DecodeString(hash); err != nil || len(hash) != 32 || sizeErr != nil || size < 1 || size > maxVideoSize {
		errorJSON(c, http.StatusBadRequest, "invalid_upload")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	var upload ObjectUpload
	var created bool
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockMediaCapacity(tx, clause.LockingStrengthUpdate); err != nil {
			return err
		}
		// Retain the existing object admission mutex for compatibility.
		var budget ObjectUploadBudget
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&budget, 1).Error; err != nil {
			return err
		}
		now, err := uploadTime(tx)
		if err != nil {
			return err
		}
		err = tx.Where("user_id = ? AND file_md5 = ? AND size = ? AND expires_at > ? AND state IN ?",
			currentID(c), hash, size, now, []string{objectUploading, objectChecking, objectReady}).Order("expires_at DESC").First(&upload).Error
		if err == nil || !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !a.directObjectUploadEnabled(c) {
			return uploadRequestError{http.StatusServiceUnavailable, "direct_upload_disabled"}
		}
		if err := a.checkUploadCapacity(tx, now, size); err != nil {
			return err
		}
		var active int64
		pending := []string{objectUploading, objectChecking, objectReady}
		if err := tx.Model(&ObjectUpload{}).Where("user_id = ? AND state IN ? AND expires_at > ?", currentID(c), pending, now).Count(&active).Error; err != nil {
			return err
		}
		if active >= 4 {
			return uploadRequestError{http.StatusTooManyRequests, "too_many_uploads"}
		}
		upload = ObjectUpload{
			ID: uuid.NewString(), UserID: currentID(c), FileMD5: hash, Size: size, State: objectUploading,
			MediaKey: "videos/" + uuid.NewString() + ".mp4", VerifyAfter: now, ExpiresAt: now.Add(objectUploadTTL),
		}
		result, err := a.objects.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
			Bucket: aws.String(objectStagingBucket), Key: aws.String(upload.key()), ContentType: aws.String("video/mp4"),
		})
		if err != nil {
			return err
		}
		upload.MultipartID = aws.ToString(result.UploadId)
		if upload.MultipartID == "" {
			return errors.New("missing multipart upload ID")
		}
		created = true
		return tx.Create(&upload).Error
	})
	if err != nil {
		// The scheduled staging lifecycle also expires sessions left by process or database failures.
		if created {
			cleanupCtx, stop := context.WithTimeout(context.Background(), objectRequestLimit)
			defer stop()
			var persisted ObjectUpload
			if lookup := a.db.WithContext(cleanupCtx).First(&persisted, "id = ?", upload.ID).Error; errors.Is(lookup, gorm.ErrRecordNotFound) {
				_ = a.objects.abort(cleanupCtx, upload.key(), upload.MultipartID)
			}
		}
		objectUploadError(c, err)
		return
	}
	respondObjectSession(c, upload)
}

func respondObjectSession(c *gin.Context, u ObjectUpload) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"uploadId": u.ID, "key": u.key(), "state": u.State, "videoId": u.VideoID, "failure": u.Failure})
}

func loadObjectUpload(db *gorm.DB, c *gin.Context) (ObjectUpload, error) {
	var u ObjectUpload
	id := c.Param("id")
	if _, err := uuid.Parse(id); err != nil {
		return u, uploadRequestError{http.StatusBadRequest, "invalid_upload"}
	}
	if err := db.Where("id = ? AND user_id = ?", id, currentID(c)).First(&u).Error; err != nil {
		return u, err
	}
	now, err := uploadTime(db)
	if err != nil {
		return u, err
	}
	if u.State != objectPublished && !u.ExpiresAt.After(now) {
		return u, uploadRequestError{http.StatusGone, "upload_expired"}
	}
	if c.Query("key") != "" && c.Query("key") != u.key() {
		return u, gorm.ErrRecordNotFound
	}
	return u, nil
}

func (a *App) objectUploadStatus(c *gin.Context) {
	u, err := loadObjectUpload(a.db.WithContext(c.Request.Context()), c)
	if err != nil {
		objectUploadError(c, err)
		return
	}
	respondObjectSession(c, u)
}

func (a *App) signObjectPart(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	u, err := loadObjectUpload(a.db.WithContext(ctx), c)
	if err != nil {
		objectUploadError(c, err)
		return
	}
	part, err := strconv.Atoi(c.Param("part"))
	if err != nil || part < 1 || part > u.partCount() || u.State != objectUploading {
		errorJSON(c, http.StatusBadRequest, "invalid_chunk")
		return
	}
	url, err := a.objects.signPart(ctx, u.key(), u.MultipartID, int32(part), u.partSize(part))
	if err != nil {
		objectUploadError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"url": url})
}

func validObjectPart(u ObjectUpload, part types.Part) bool {
	n := int(aws.ToInt32(part.PartNumber))
	return n > 0 && n <= u.partCount() && aws.ToInt64(part.Size) == u.partSize(n) && cleanETag(aws.ToString(part.ETag)) != ""
}

func cleanETag(tag string) string { return strings.Trim(strings.TrimSpace(tag), `"`) }

func (a *App) objectUploadParts(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	u, err := loadObjectUpload(a.db.WithContext(ctx), c)
	if err != nil {
		objectUploadError(c, err)
		return
	}
	if u.State != objectUploading {
		errorJSON(c, http.StatusConflict, "already_completed")
		return
	}
	parts, err := a.objects.listParts(ctx, u.key(), u.MultipartID)
	if err != nil {
		// A successful completion may have lost its API response before state was committed.
		if objectErrorCode(err) == "NoSuchUpload" && a.stagedObjectMatches(ctx, u) {
			if update := a.db.WithContext(ctx).Model(&ObjectUpload{}).Where("id = ? AND state = ?", u.ID, objectUploading).
				Updates(map[string]any{"state": objectChecking, "verify_after": time.Now()}).Error; update == nil {
				errorJSON(c, http.StatusConflict, "already_completed")
				return
			}
		}
		objectUploadError(c, err)
		return
	}
	valid := make([]types.Part, 0, len(parts))
	for _, part := range parts {
		if validObjectPart(u, part) {
			valid = append(valid, part)
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, valid)
}

type objectCompletionPart struct {
	PartNumber int
	ETag       string
}

func verifyObjectParts(u ObjectUpload, submitted []objectCompletionPart, stored []types.Part) ([]types.CompletedPart, error) {
	if len(submitted) != u.partCount() || len(stored) != u.partCount() {
		return nil, uploadRequestError{http.StatusConflict, "missing_chunk"}
	}
	parts := make([]types.CompletedPart, u.partCount())
	for _, part := range stored {
		if !validObjectPart(u, part) {
			return nil, uploadRequestError{http.StatusBadRequest, "chunk_size_mismatch"}
		}
		parts[int(*part.PartNumber)-1] = types.CompletedPart{PartNumber: part.PartNumber, ETag: part.ETag}
	}
	for i, part := range submitted {
		if part.PartNumber != i+1 || parts[i].PartNumber == nil || cleanETag(part.ETag) != cleanETag(aws.ToString(parts[i].ETag)) {
			return nil, uploadRequestError{http.StatusBadRequest, "chunk_checksum_mismatch"}
		}
	}
	return parts, nil
}

func (a *App) stagedObjectMatches(ctx context.Context, u ObjectUpload) bool {
	head, err := a.objects.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(objectStagingBucket), Key: aws.String(u.key())})
	return err == nil && head.ContentLength != nil && *head.ContentLength == u.Size
}

func (a *App) completeObjectUpload(c *gin.Context) {
	var req struct{ Parts []objectCompletionPart }
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16384)
	if c.ShouldBindJSON(&req) != nil {
		errorJSON(c, http.StatusBadRequest, "invalid_upload")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	var key string
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		u, err := loadObjectUpload(tx.Clauses(clause.Locking{Strength: "UPDATE"}), c)
		if err != nil {
			return err
		}
		key = u.key()
		switch u.State {
		case objectChecking, objectReady, objectPublished:
			return nil
		case objectUploading:
		default:
			return uploadRequestError{http.StatusConflict, "invalid_upload"}
		}
		stored, err := a.objects.listParts(ctx, key, u.MultipartID)
		if err == nil {
			parts, validation := verifyObjectParts(u, req.Parts, stored)
			if validation != nil {
				return validation
			}
			_, err = a.objects.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
				Bucket: aws.String(objectStagingBucket), Key: aws.String(key), UploadId: aws.String(u.MultipartID),
				MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
			})
		}
		if err != nil && objectErrorCode(err) != "NoSuchUpload" {
			return err
		}
		if !a.stagedObjectMatches(ctx, u) {
			return fmt.Errorf("uploaded object is missing or differs from expected length for %s", u.ID)
		}
		return tx.Model(&u).Updates(map[string]any{"state": objectChecking, "verify_after": time.Now()}).Error
	})
	if err != nil {
		objectUploadError(c, err)
		return
	}
	// The staging object remains private. Uppy only uses this string as upload metadata.
	c.JSON(http.StatusOK, gin.H{"key": key, "location": "/api/v1/object-uploads/" + c.Param("id")})
}

func (a *App) cancelObjectUpload(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
	defer cancel()
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		u, err := loadObjectUpload(tx.Clauses(clause.Locking{Strength: "UPDATE"}), c)
		if err != nil {
			return err
		}
		if u.State == objectPublished || u.State == objectCancelled {
			return nil
		}
		if err := a.objects.removeUnpublished(ctx, u); err != nil {
			return err
		}
		return tx.Model(&u).Update("state", objectCancelled).Error
	})
	if err != nil {
		objectUploadError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *objectStorage) removeUnpublished(ctx context.Context, u ObjectUpload) error {
	if err := s.abort(ctx, u.key(), u.MultipartID); err != nil {
		return err
	}
	if err := s.delete(ctx, objectStagingBucket, u.key()); err != nil {
		return err
	}
	return s.delete(ctx, objectMediaBucket, u.MediaKey)
}
