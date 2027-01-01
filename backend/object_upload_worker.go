package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (a *App) runObjectUploadWorker(ctx context.Context) {
	worker := time.NewTicker(2 * time.Second)
	defer worker.Stop()
	cleanup := time.NewTicker(5 * time.Minute)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-worker.C:
			if err := a.verifyNextObject(ctx); err != nil && ctx.Err() == nil {
				log.Printf("verify staged video: %v", err)
			}
		case <-cleanup.C:
			if err := a.cleanupObjectUploads(ctx); err != nil && ctx.Err() == nil {
				log.Printf("cleanup staged video: %v", err)
			}
		}
	}
}

func (a *App) verifyNextObject(ctx context.Context) error {
	const verifyLimit = 2 * time.Minute
	ctx, cancel := context.WithTimeout(ctx, verifyLimit)
	defer cancel()
	now := time.Now().Truncate(time.Second)
	lease := now.Add(verifyLimit + 15*time.Second)
	var u ObjectUpload
	err := a.db.WithContext(ctx).Where("state = ? AND verify_after <= ? AND expires_at > ?", objectChecking, now, now).
		Order("verify_after, id").First(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	claim := a.db.WithContext(ctx).Model(&u).Where("state = ? AND verify_after <= ?", objectChecking, now).Update("verify_after", lease)
	if claim.Error != nil || claim.RowsAffected != 1 {
		return claim.Error
	}
	failure, err := a.verifyStagedVideo(ctx, u)
	// If the worker dies or the claim cannot be updated, the lease expires and another pass retries it.
	if err != nil {
		_ = a.db.WithContext(ctx).Model(&u).Where("state = ? AND verify_after = ?", objectChecking, lease).
			Update("verify_after", time.Now().Add(15*time.Second)).Error
		return err
	}
	state := objectReady
	if failure != "" {
		state = objectInvalid
	}
	return a.db.WithContext(ctx).Model(&u).Where("state = ? AND verify_after = ?", objectChecking, lease).
		Updates(map[string]any{"state": state, "failure": failure}).Error
}

func (a *App) verifyStagedVideo(ctx context.Context, u ObjectUpload) (string, error) {
	obj, err := a.objects.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(objectStagingBucket), Key: aws.String(u.key())})
	if err != nil {
		return "", err
	}
	defer obj.Body.Close()
	return checkVideoContent(obj.Body, u.Size, u.FileMD5)
}

func checkVideoContent(body io.Reader, size int64, checksum string) (string, error) {
	if size < 12 {
		return "mp4_required", nil
	}
	header := make([]byte, 12)
	if _, err := io.ReadFull(body, header); err != nil {
		return "", err
	}
	if string(header[4:8]) != "ftyp" {
		return "mp4_required", nil
	}
	hash := md5.New()
	_, _ = hash.Write(header)
	n, err := io.Copy(hash, io.LimitReader(body, size-int64(len(header))+1))
	if err != nil {
		return "", err
	}
	if n+int64(len(header)) != size || hex.EncodeToString(hash.Sum(nil)) != checksum {
		return "file_checksum_mismatch", nil
	}
	return "", nil
}

func (a *App) cleanupObjectUploads(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, objectRequestLimit)
	defer cancel()
	var expired []ObjectUpload
	if err := a.db.WithContext(ctx).Where("expires_at <= UTC_TIMESTAMP(3) AND (state <> ? OR multipart_id <> '')", objectPublished).Order("expires_at").Limit(50).Find(&expired).Error; err != nil {
		return err
	}
	var failed error
	for _, row := range expired {
		err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var u ObjectUpload
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&u, "id = ?", row.ID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			// Publication may have committed between the candidate scan and lock.
			if u.State == objectPublished {
				// Keep the receipt for keyed replays. Clear the staging marker only
				// after the delete succeeds, so a failed cleanup retries safely.
				if err := a.objects.delete(ctx, objectStagingBucket, u.key()); err != nil {
					return err
				}
				return tx.Model(&u).Update("multipart_id", "").Error
			}
			err = a.objects.removeUnpublished(ctx, u)
			if err != nil {
				return err
			}
			return tx.Delete(&u).Error
		})
		failed = errors.Join(failed, err)
		if ctx.Err() != nil {
			break
		}
	}
	return failed
}
