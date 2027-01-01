package main

import (
	"bufio"
	"context"
	"errors"
	"gorm.io/gorm"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const maxImageSize int64 = 10 << 20

func coverDir(uid uint) string {
	return filepath.Join("tmp", "covers", strconv.FormatUint(uint64(uid), 10))
}

func (a *App) saveImage(c *gin.Context, folder string) (string, error) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxImageSize+1024)
	parts, err := c.Request.MultipartReader()
	if err != nil {
		return "", err
	}
	for {
		part, err := parts.NextPart()
		if err != nil {
			return "", err
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}
		// Only buffer the sniffing prefix. Stream the full image to private staging.
		src := bufio.NewReader(part)
		header, err := src.Peek(512)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		var ext string
		switch http.DetectContentType(header) {
		case "image/jpeg":
			ext = ".jpg"
		case "image/png":
			ext = ".png"
		case "image/webp":
			ext = ".webp"
		default:
			return "", errors.New("unsupported image")
		}
		root := a.cfg.DataDir
		path, err := stageFile(root, "image-", func(f *os.File) error {
			n, err := io.Copy(f, io.LimitReader(src, maxImageSize+1))
			if err != nil {
				return err
			}
			if n > maxImageSize {
				return errors.New("image too large")
			}
			return f.Chmod(0640)
		})
		if err != nil {
			return "", err
		}
		defer os.Remove(path)
		if err := os.MkdirAll(filepath.Join(root, folder), 0750); err != nil {
			return "", err
		}
		name := uuid.NewString() + ext
		if err := os.Rename(path, filepath.Join(root, folder, name)); err != nil {
			return "", err
		}
		return name, nil
	}
}

func (a *App) uploadAvatar(c *gin.Context) {
	folder := filepath.Join("media", "avatars")
	useObjects := a.objects != nil && a.cfg.ObjectStorage.ReadFirst
	if useObjects {
		folder = filepath.Join("tmp", "avatars")
	}
	name, err := a.saveImage(c, folder)
	if err != nil {
		errorJSON(c, 400, "invalid_image")
		return
	}
	key := "avatars/" + name
	url := mediaURL(key)
	db := a.db.WithContext(c.Request.Context())
	update := func(tx *gorm.DB) error {
		return tx.Model(&User{}).Where("id = ?", currentID(c)).Update("avatar_url", url).Error
	}
	if useObjects {
		ctx, cancel := context.WithTimeout(c.Request.Context(), objectRequestLimit)
		defer cancel()
		src := filepath.Join(a.cfg.DataDir, folder, name)
		defer os.Remove(src)
		file, err := os.Open(src)
		if err != nil {
			objectUploadError(c, err)
			return
		}
		defer file.Close()
		if err := a.objects.importFile(ctx, key, file); err != nil {
			objectUploadError(c, err)
			return
		}
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := registerObjectMedia(tx, key); err != nil {
				return err
			}
			return update(tx)
		})
		if err != nil {
			objectUploadError(c, err)
			return
		}
	} else if err := update(db); err != nil {
		errorJSON(c, 500, "update_failed")
		return
	}
	a.invalidateAuthor(currentID(c))
	c.JSON(200, gin.H{"url": url})
}

func (a *App) uploadCover(c *gin.Context) {
	name, err := a.saveImage(c, coverDir(currentID(c)))
	if err != nil {
		errorJSON(c, 400, "invalid_image")
		return
	}
	c.JSON(201, gin.H{"coverId": name})
}
