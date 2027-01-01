package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gin-gonic/gin"
)

func TestObjectPartURLBindsExpectedLengthAndBrowserOrigin(t *testing.T) {
	store, err := newObjectStorage(objectStorageConfig{
		Endpoint: "http://127.0.0.1:9000", PublicEndpoint: "https://video.example.test",
		AccessKey: "testaccess", SecretKey: "testsecret", Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := store.signPart(context.Background(), "pending/file.mp4", "minio-upload", 2, 42)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "video.example.test" || u.Path != "/owlet-staging/pending/file.mp4" ||
		u.Query().Get("partNumber") != "2" || u.Query().Get("uploadId") != "minio-upload" ||
		!strings.Contains(u.Query().Get("X-Amz-SignedHeaders"), "content-length") {
		t.Fatalf("invalid presigned part target %s", u.Path)
	}
}

func TestObjectCompletionUsesStorageEvidence(t *testing.T) {
	u := ObjectUpload{Size: chunkSize + 9}
	stored := []types.Part{
		{PartNumber: aws.Int32(2), Size: aws.Int64(9), ETag: aws.String(`"second"`)},
		{PartNumber: aws.Int32(1), Size: aws.Int64(chunkSize), ETag: aws.String(`"first"`)},
	}
	parts := []objectCompletionPart{{1, "first"}, {2, "second"}}
	completed, err := verifyObjectParts(u, parts, stored)
	if err != nil || len(completed) != 2 || *completed[0].PartNumber != 1 || *completed[1].PartNumber != 2 {
		t.Fatalf("valid parts rejected: %v", err)
	}
	parts[1].ETag = "other"
	if _, err := verifyObjectParts(u, parts, stored); err == nil {
		t.Fatal("accepted a substituted ETag")
	}
	parts[1].ETag = "second"
	stored[0].Size = aws.Int64(10)
	if _, err := verifyObjectParts(u, parts, stored); err == nil {
		t.Fatal("accepted a part of the wrong size")
	}
}

func TestStagedVideoIntegrity(t *testing.T) {
	data := []byte("1234ftypabcdsome video content")
	digest := md5.Sum(data)
	checksum := hex.EncodeToString(digest[:])
	if failure, err := checkVideoContent(bytes.NewReader(data), int64(len(data)), checksum); err != nil || failure != "" {
		t.Fatalf("valid staged video rejected: %s %v", failure, err)
	}
	data[len(data)-1] = '0'
	if failure, err := checkVideoContent(bytes.NewReader(data), int64(len(data)), checksum); err != nil || failure != "file_checksum_mismatch" {
		t.Fatalf("incorrect bytes accepted: %s %v", failure, err)
	}
}

func TestLegacyMediaRangeDuringObjectRollout(t *testing.T) {
	app := &App{cfg: Config{DataDir: t.TempDir()}}
	dir := filepath.Join(app.cfg.DataDir, "media", "videos")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old.mp4"), []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.GET("/media/*key", app.serveMedia)
	req := httptest.NewRequest(http.MethodGet, "/media/videos/old.mp4", nil)
	req.Header.Set("Range", "bytes=2-4")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Range") != "bytes 2-4/10" || rec.Body.String() != "234" {
		t.Fatalf("expected byte range, got %d %s", rec.Code, rec.Body.String())
	}
}
