package main

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Every verified database has this stable singleton. Only lock it, never
// update migration state. InnoDB releases the lock on commit or rollback;
// no session lock can leak into the connection pool.
func lockMediaCapacity(tx *gorm.DB, strength string) error {
	return tx.Select("id").Clauses(clause.Locking{Strength: strength}).
		Take(&CoreMigration{}, "id = ? AND state = ?", coreBaseline, "verified").Error
}

// Read the primary's clock after waiting for locks. MySQL evaluates
// UTC_TIMESTAMP at statement start, so it cannot be part of the locking read.
func uploadTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	err := tx.Raw("SELECT UTC_TIMESTAMP(3)").Row().Scan(&now)
	return now, err
}

// Both upload backends acquire the same admission lock before the first
// consistent read. The production object_upload_budgets row remains intact.
func (a *App) checkUploadCapacity(tx *gorm.DB, now time.Time, size int64) error {
	capacity := a.cfg.MaxMediaBytes
	if a.hasObjectUploads || a.objects != nil {
		var reserved int64
		if err := tx.Model(&ObjectUpload{}).Where("state IN ? AND expires_at > ?", []string{objectUploading, objectChecking, objectReady}, now).Select("COALESCE(SUM(size),0)").Scan(&reserved).Error; err != nil {
			return err
		}
		if reserved > capacity {
			return errMediaCapacity
		}
		capacity -= reserved
	}
	return checkMediaCapacity(tx, now.Add(-uploadTTL), capacity, size)
}

// Each live unpublished upload reserves its declared bytes, including after
// assembly. Publishing moves them to video in one commit. Moderated videos
// still occupy disk and are absent from the public videos view.
func checkMediaCapacity(tx *gorm.DB, cutoff time.Time, capacity, size int64) error {
	if size > capacity {
		return errMediaCapacity
	}
	var used int64
	err := tx.Raw(`SELECT
        (SELECT COALESCE(SUM(size),0) FROM video) +
        (SELECT COALESCE(SUM(size),0) FROM uploads WHERE published = 0 AND created_at > ?)`, cutoff).Row().Scan(&used)
	if err != nil {
		return err
	}
	if used > capacity-size {
		return errMediaCapacity
	}
	return nil
}

// Publications may run together. A new admission must wait until they have
// committed or rolled back, even when an upload crosses its expiry mid-commit.
func lockPublishUpload(tx *gorm.DB, id string, uid uint) (Upload, error) {
	if err := lockMediaCapacity(tx, clause.LockingStrengthShare); err != nil {
		return Upload{}, err
	}
	return lockActiveUpload(tx, id, uid)
}

// Streaming, assembly and lock waits can outlive the initial HTTP check.
// A committed publication no longer consumes a reservation and can be replayed.
func lockActiveUpload(tx *gorm.DB, id string, uid uint) (Upload, error) {
	u, err := lockUpload(tx, id, uid)
	if err != nil || u.Published {
		return u, err
	}
	now, err := uploadTime(tx)
	if err != nil {
		return Upload{}, err
	}
	if !u.CreatedAt.After(now.Add(-uploadTTL)) {
		return Upload{}, errUploadExpired
	}
	return u, nil
}
