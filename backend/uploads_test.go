package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestUploadStaging(t *testing.T) {
	root := t.TempDir()
	u := Upload{ID: uuid.NewString(), Chunks: 1, Size: 12}
	if err := os.MkdirAll(filepath.Join(root, "tmp", u.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := stageChunk(root, strings.NewReader("chunk"), 5, "wrong"); !errors.Is(err, errChunkChecksum) {
		t.Fatal(err)
	}
	if _, err := assembleUpload(t.Context(), root, u); !errors.Is(err, errMissingChunk) {
		t.Fatal(err)
	}
	content := []byte("not an mp4!!")
	if err := os.WriteFile(u.chunkPath(root, 0), content, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := assembleUpload(t.Context(), root, u); !errors.Is(err, errFileChecksum) {
		t.Fatal(err)
	}
	u.FileMD5 = fmt.Sprintf("%x", md5.Sum(content))
	if _, err := assembleUpload(t.Context(), root, u); !errors.Is(err, errMP4) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := assembleUpload(ctx, root, u); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "tmp")); err != nil || len(entries) != 1 {
		t.Fatalf("staging leak: %v %v", entries, err)
	}
	for _, id := range []string{".", "..", "../" + uuid.NewString() + ".jpg", uuid.NewString() + ".html", "bad.webp"} {
		if validCoverID(id) {
			t.Errorf("accepted cover %q", id)
		}
	}
}

func TestPublishLinksRetryAndRollback(t *testing.T) {
	root := t.TempDir()
	video := mediaLink{filepath.Join(root, "staged"), filepath.Join(root, "published")}
	cover := mediaLink{filepath.Join(root, "cover"), filepath.Join(root, "collision")}
	files := []mediaLink{video, cover}
	for _, path := range []string{video.source, cover.source, cover.destination} {
		if err := os.WriteFile(path, []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := linkMedia(files); !errors.Is(err, errMediaStorage) {
		t.Fatal("accepted unrelated cover", err)
	}
	if _, err := os.Stat(video.destination); !os.IsNotExist(err) {
		t.Fatalf("video leaked after rollback: %v", err)
	}
	if b, err := os.ReadFile(cover.destination); err != nil || string(b) != cover.destination {
		t.Fatal("overwrote existing file")
	}
	for i := 0; i < 2; i++ {
		if err := linkMedia(files[:1]); err != nil {
			t.Fatal("retry failed", err)
		}
	}
}

func uploadTestToken(t *testing.T, a *App, name string) (uint, string) {
	t.Helper()
	u := User{Username: name, PasswordHash: "not-a-login"}
	if err := a.createCoreUser(a.db, &u); err != nil {
		t.Fatal(err)
	}
	s := Session{ID: uuid.NewString(), UserID: u.ID, RefreshHash: "test", ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	token, err := a.signToken(u.ID, s.ID, "access", accessTTL)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID, token
}

// Each group starts together. The caller checks every response on the test goroutine.
func concurrentRequests(n int, send func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, n)
	for range n {
		go func() { <-start; results <- send() }()
	}
	close(start)
	replies := make([]*httptest.ResponseRecorder, n)
	for i := range replies {
		replies[i] = <-results
	}
	return replies
}

func TestUploadPublication(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	clip, err := os.ReadFile("testdata/seed/clip-0.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Append a valid MP4 free-space box. The second chunk is short and is sent first.
	padding := make([]byte, chunkSize)
	binary.BigEndian.PutUint32(padding, uint32(chunkSize))
	copy(padding[4:], "free")
	clip = append(clip, padding...)
	a := &App{db: db, core: &coreServices{}, cfg: Config{JWTSecret: strings.Repeat("x", 32), DataDir: root, MaxMediaBytes: int64(len(clip))}.defaults()}
	uid, token := uploadTestToken(t, a, "publisher")
	_, other := uploadTestToken(t, a, "another_user")
	router := a.router()
	send := func(req *http.Request, auth string) *httptest.ResponseRecorder {
		req.Header.Set("Authorization", "Bearer "+auth)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return send(req, token)
	}
	check := func(w *httptest.ResponseRecorder, status int, contains string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("want %d %q, got %d %s", status, contains, w.Code, w.Body.String())
		}
	}
	hash := fmt.Sprintf("%x", md5.Sum(clip))
	initBody := fmt.Sprintf(`{"md5":%q,"size":%d,"chunks":2}`, hash, len(clip))
	init := func() *httptest.ResponseRecorder { return post("/api/v1/uploads", initBody) }
	var id string
	if free, err := freeBytes(root); err == nil && free < diskReserve+uint64(len(clip)) {
		// /tmp may be a small tmpfs. Exercise the space check, then seed an existing session.
		check(init(), 507, "disk_space_low")
		id = uuid.NewString()
		if err := db.Create(&Upload{ID: id, UserID: uid, FileMD5: hash, Size: int64(len(clip)), Chunks: 2}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range concurrentRequests(4, init) {
		check(w, 201, "chunkSize")
		var response struct{ ID string }
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.ID == "" {
			t.Fatal(w.Body.String())
		}
		if id != "" && response.ID != id {
			t.Fatal("concurrent init created duplicate uploads")
		}
		id = response.ID
	}
	path := "/api/v1/uploads/" + id
	get := func() *httptest.ResponseRecorder { return send(httptest.NewRequest("GET", path, nil), token) }
	check(send(httptest.NewRequest("GET", path, nil), other), 404, "upload_not_found")
	complete := func() *httptest.ResponseRecorder { return post(path+"/complete", "") }
	check(complete(), 409, "missing_chunk")
	put := func(index int, body io.Reader, digest string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", fmt.Sprintf("%s/chunks/%d", path, index), body)
		req.ContentLength = (Upload{Size: int64(len(clip))}).chunkBytes(index)
		req.Header.Set("X-Chunk-MD5", digest)
		return send(req, token)
	}
	first, last := clip[:chunkSize], clip[chunkSize:]
	lastHash := fmt.Sprintf("%x", md5.Sum(last))
	check(put(1, bytes.NewReader(last), "wrong"), 400, "chunk_checksum_mismatch")
	check(get(), 200, `"uploaded":[]`)
	check(put(1, bytes.NewReader(last), lastHash), 200, "ok")
	check(init(), 201, id)
	check(get(), 200, `"uploaded":[1]`)
	check(complete(), 409, "missing_chunk")
	check(put(0, bytes.NewReader(first), fmt.Sprintf("%x", md5.Sum(first))), 200, "ok")
	check(get(), 200, `"uploaded":[0,1]`)

	// Stall a retransmission after initial authorization but before the final rename.
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	late := make(chan *httptest.ResponseRecorder, 1)
	go func() { defer reader.Close(); late <- put(1, reader, lastHash) }()
	if _, err := writer.Write(last[:1]); err != nil {
		t.Fatal(err)
	}
	for _, w := range concurrentRequests(4, complete) {
		check(w, 200, id)
	}
	if _, err := writer.Write(last[1:]); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	check(<-late, 409, "already_completed")
	check(get(), 200, `"completed":true`)
	check(init(), 201, id)
	if _, err := os.Stat(filepath.Join(root, "tmp", id)); !os.IsNotExist(err) {
		t.Fatal("late chunk recreated upload directory")
	}

	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	file, err := mw.CreateFormFile("file", "cover.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/v1/covers", &form)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	cover := send(req, token)
	check(cover, 201, "coverId")
	var result struct{ CoverID string }
	if err := json.Unmarshal(cover.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("影", 80) + " #Owlet"
	body := fmt.Sprintf(`{"uploadId":%q,"title":%q,"description":"#owlet #视频","coverId":%q}`, id, title, result.CoverID)
	publish := func() *httptest.ResponseRecorder { return post("/api/v1/videos", body) }

	// A failed outbox insert must roll back all rows and leave BOTH sources retryable.
	if err := db.Migrator().RenameTable(&Outbox{}, "offline_outbox"); err != nil {
		t.Fatal(err)
	}
	check(publish(), 500, "publish_failed")
	if err := db.Migrator().RenameTable("offline_outbox", &Outbox{}); err != nil {
		t.Fatal(err)
	}
	check(get(), 200, `"published":false`)
	check(init(), 201, id)
	check(post("/api/v1/uploads", strings.Replace(initBody, hash, strings.Repeat("a", 32), 1)), 507, "media_capacity_reached")
	var video Video
	published := 0
	for _, w := range concurrentRequests(4, publish) {
		if w.Code == 404 {
			check(w, 404, "upload_not_found")
			continue
		}
		check(w, 201, title)
		if err := json.Unmarshal(w.Body.Bytes(), &video); err != nil {
			t.Fatal(err)
		}
		published++
	}
	if published != 1 {
		t.Fatalf("expected one publish, got %d", published)
	}
	for table, want := range map[string]int64{"video": 1, "video_stat": 1, "video_tags": 2, "outboxes": 1} {
		var n int64
		if err := db.Table(table).Count(&n).Error; err != nil || n != want {
			t.Fatalf("%s: got %d want %d (%v)", table, n, want, err)
		}
	}
	check(get(), 200, `"published":true`)
	if got, err := os.ReadFile(filepath.Join(root, video.PlayURL)); err != nil || !bytes.Equal(got, clip) {
		t.Fatal("published media differs", err)
	}
	if info, err := os.Stat(filepath.Join(root, video.CoverURL)); err != nil || !info.Mode().IsRegular() {
		t.Fatal("published cover missing", err)
	}
	if err := db.Table("video").Where("id=?", video.ID).Update("status", 3).Error; err != nil {
		t.Fatal(err)
	}
	check(init(), 507, "media_capacity_reached")
	// The published upload and hidden video represent the same bytes.
	if err := checkMediaCapacity(db, time.Now().Add(-uploadTTL), int64(len(clip))+1, 1); err != nil {
		t.Fatalf("publication counted twice: %v", err)
	}
}

func TestUploadCleanupBoundaries(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	u := Upload{ID: uuid.NewString()}
	for _, dir := range []string{filepath.Join(root, "tmp", u.ID), filepath.Join(root, "media", "videos")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(other, "pending.mp4"), filepath.Join(root, "media", "videos", "keep.mp4")} {
		if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		u.StoredPath = path
		if !errors.Is(u.removeStaging(root), errMissingUpload) {
			t.Fatal("unsafe cleanup", path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("unrelated media removed", err)
		}
	}
	u.StoredPath = ""
	interrupted := filepath.Join(root, "tmp", u.ID+".mp4")
	if err := os.WriteFile(interrupted, []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := u.removeStaging(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(interrupted); !os.IsNotExist(err) {
		t.Fatal("interrupted assembly survived cleanup")
	}
}
