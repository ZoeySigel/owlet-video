package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"gorm.io/gorm"
)

func runObjectStorageCommand(mode string, args []string, db *gorm.DB, cfg Config, objects *objectStorage) bool {
	ctx := context.Background()
	var err error
	switch mode {
	case "init-object-storage":
		err = initObjectSchema(db)
	case "check-object-storage":
		if objects == nil {
			log.Fatal("object storage is not configured")
		}
		ctx, cancel := context.WithTimeout(ctx, objectRequestLimit)
		if err = checkObjectSchema(db.WithContext(ctx)); err == nil {
			err = objects.check(ctx)
		}
		cancel()
	case "migrate-object-media":
		if objects == nil || len(args) > 1 || (len(args) == 1 && args[0] != "--apply") {
			log.Fatal("configure object storage and run migrate-object-media [--apply]")
		}
		err = migrateObjectMedia(ctx, db, objects, filepath.Join(cfg.DataDir, "media"), len(args) == 1)
	case "restore-object-media":
		if objects == nil || len(args) != 1 {
			log.Fatal("configure object storage and run restore-object-media SNAPSHOT_MEDIA_DIR")
		}
		err = migrateObjectMedia(ctx, db, objects, args[0], true)
	case "backup-object-media":
		if len(args) != 2 {
			log.Fatal("configure object storage and run backup-object-media SNAPSHOT_DIR PREVIOUS_SNAPSHOT_DIR")
		}
		err = backupObjectMedia(ctx, db, objects, args[0], args[1])
	default:
		return false
	}
	if err != nil {
		log.Fatal(err)
	}
	return true
}

func migrateObjectMedia(ctx context.Context, db *gorm.DB, objects *objectStorage, source string, apply bool) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	var count, bytes int64
	err = fs.WalkDir(root.FS(), ".", func(key string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !validMediaKey(key) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("media file is not regular: %s", key)
		}
		if apply {
			file, err := root.Open(filepath.FromSlash(key))
			if err != nil {
				return err
			}
			defer file.Close()
			itemCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if err := objects.importFile(itemCtx, key, file); err != nil {
				return fmt.Errorf("migrate %s: %w", key, err)
			}
			if err := registerObjectMedia(db.WithContext(itemCtx), key); err != nil {
				return err
			}
		}
		count++
		bytes += info.Size()
		return nil
	})
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"applied": apply, "files": count, "bytes": bytes})
}

type mediaSnapshotEntry struct {
	ETag string `json:"etag"`
	Size int64  `json:"size"`
}

const mediaManifest = "object-media.json"

func backupObjectMedia(ctx context.Context, db *gorm.DB, objects *objectStorage, target, previous string) error {
	// A missing service drop-in must never turn a partial snapshot into a
	// successful backup. Local-only installations can predate object tables.
	if objects == nil {
		var exists bool
		if err := db.WithContext(ctx).Raw("SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='object_media')").Row().Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return nil
		}
		var count int64
		if err := db.WithContext(ctx).Model(&ObjectMedia{}).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return errors.New("registered media require object storage credentials for backup")
		}
		return nil
	}
	var keys []string
	if err := db.WithContext(ctx).Model(&ObjectMedia{}).Order("media_key").Pluck("media_key", &keys).Error; err != nil {
		return err
	}
	prior := map[string]mediaSnapshotEntry{}
	if previous != "" {
		raw, err := os.ReadFile(filepath.Join(previous, mediaManifest))
		if err == nil {
			if err := json.Unmarshal(raw, &prior); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	manifest := make(map[string]mediaSnapshotEntry, len(keys))
	for _, key := range keys {
		if !validMediaKey(key) {
			return fmt.Errorf("invalid media path in snapshot: %q", key)
		}
		entry, err := objects.backupMediaFile(ctx, key, target, previous, prior[key])
		if err != nil {
			return fmt.Errorf("back up %s: %w", key, err)
		}
		manifest[key] = entry
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(target, mediaManifest), raw, 0600)
}

func (s *objectStorage) backupMediaFile(ctx context.Context, key, target, previous string, prior mediaSnapshotEntry) (mediaSnapshotEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	head, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(objectMediaBucket), Key: aws.String(key)})
	if err != nil {
		return mediaSnapshotEntry{}, err
	}
	if head.ETag == nil || head.ContentLength == nil {
		return mediaSnapshotEntry{}, errors.New("object metadata is missing")
	}
	entry := mediaSnapshotEntry{ETag: aws.ToString(head.ETag), Size: aws.ToInt64(head.ContentLength)}
	name := filepath.Join(target, "media", filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(name), 0750); err != nil {
		return entry, err
	}
	if previous != "" && entry == prior {
		priorName := filepath.Join(previous, "media", filepath.FromSlash(key))
		if info, err := os.Stat(priorName); err == nil && info.Mode().IsRegular() && info.Size() == entry.Size {
			// A separate temporary link keeps the rsync snapshot intact if linking fails.
			link := name + ".object-link"
			if err := os.Link(priorName, link); err == nil {
				defer os.Remove(link)
				return entry, os.Rename(link, name)
			}
		}
	}
	obj, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(objectMediaBucket), Key: aws.String(key), IfMatch: head.ETag,
	})
	if err != nil {
		return entry, err
	}
	defer obj.Body.Close()
	file, err := os.CreateTemp(filepath.Dir(name), ".object-backup-*")
	if err != nil {
		return entry, err
	}
	defer os.Remove(file.Name())
	n, copyErr := io.Copy(file, io.LimitReader(obj.Body, entry.Size+1))
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return entry, err
	}
	if n != entry.Size {
		return entry, errors.New("object changed size during backup")
	}
	return entry, os.Rename(file.Name(), name)
}
