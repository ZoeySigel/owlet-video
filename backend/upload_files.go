package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

var (
	errMissingChunk  = errors.New("missing_chunk")
	errChunkChecksum = errors.New("chunk_checksum_mismatch")
	errFileChecksum  = errors.New("file_checksum_mismatch")
	errMP4           = errors.New("mp4_required")
)

func (u Upload) chunkPath(root string, i int) string {
	return filepath.Join(root, "tmp", u.ID, fmt.Sprintf("%03d", i))
}

func (u Upload) chunkBytes(i int) int64 {
	return min(chunkSize, u.Size-int64(i)*chunkSize)
}

// On success the caller owns the closed file and must rename or remove it.
func stageFile(root, pattern string, write func(*os.File) error) (string, error) {
	f, err := os.CreateTemp(filepath.Join(root, "tmp"), pattern)
	if err != nil {
		return "", err
	}
	err = write(f)
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func stageChunk(root string, src io.Reader, expected int64, checksum string) (string, error) {
	return stageFile(root, "incoming-", func(f *os.File) error {
		h := md5.New()
		n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, expected+1))
		if err != nil {
			return err
		}
		if n != expected || !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), checksum) {
			return errChunkChecksum
		}
		return nil
	})
}

func assembleUpload(ctx context.Context, root string, u Upload) (string, error) {
	return stageFile(root, "assembled-", func(f *os.File) error {
		h := md5.New()
		dst := io.MultiWriter(f, h)
		buf := make([]byte, 64<<10)
		for i := 0; i < u.Chunks; i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			part, err := os.Open(u.chunkPath(root, i))
			if os.IsNotExist(err) {
				return errMissingChunk
			}
			if err != nil {
				return err
			}
			size := u.chunkBytes(i)
			n, err := io.CopyBuffer(dst, io.LimitReader(part, size+1), buf)
			part.Close()
			if err != nil {
				return err
			}
			if n != size {
				return errFileChecksum
			}
		}
		if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), u.FileMD5) {
			return errFileChecksum
		}
		var header [12]byte
		if _, err := f.ReadAt(header[:], 0); err != nil || string(header[4:8]) != "ftyp" {
			return errMP4
		}
		return f.Sync()
	})
}

// Migrated, completed uploads may be stored at the data root rather than in
// tmp. Never publish or unlink a path that escapes that root or is already in
// the public media tree, even if a legacy database contains a stale filename.
func pendingFile(root, path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errMissingUpload
	}
	resolve := func(name string) (string, error) {
		abs, err := filepath.Abs(name)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	base, err := resolve(root)
	if err != nil {
		return nil, err
	}
	target, err := resolve(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(base, target)
	head, _, _ := strings.Cut(rel, string(filepath.Separator))
	if err != nil || !filepath.IsLocal(rel) || strings.EqualFold(head, "media") {
		return nil, errMissingUpload
	}
	return info, nil
}

func (u Upload) removeStaging(root string) error {
	if _, err := uuid.Parse(u.ID); err != nil {
		return err
	}
	path := u.StoredPath
	if path == "" {
		// A crash between the rename and the completion commit may leave this file.
		path = filepath.Join(root, "tmp", u.ID+".mp4")
	}
	if _, err := pendingFile(root, path); err == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(filepath.Join(root, "tmp", u.ID))
}
