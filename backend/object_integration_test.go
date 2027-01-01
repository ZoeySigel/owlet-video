package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// Only use a disposable local MinIO. Never use the application's object
// credentials or a production bucket for integration checks.
func testObjects(t *testing.T) *objectStorage {
	t.Helper()
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		t.Skip("TEST_MINIO_ENDPOINT not configured")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatal("expected isolated loopback MinIO")
	}
	s, err := newObjectStorage(objectStorageConfig{Endpoint: endpoint, PublicEndpoint: endpoint, AccessKey: os.Getenv("TEST_MINIO_USER"), SecretKey: os.Getenv("TEST_MINIO_PASSWORD"), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{objectMediaBucket, objectStagingBucket} {
		if _, err := s.client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil && objectErrorCode(err) != "BucketAlreadyOwnedByYou" {
			t.Fatal(err)
		}
	}
	return s
}

func TestObjectStorageLifecycle(t *testing.T) {
	store := testObjects(t)
	db := isolatedCoreDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(initializeCoreDatabase(db))
	must(checkObjectSchema(db))
	a := &App{db: db, objects: store, core: &coreServices{}, cfg: Config{JWTSecret: strings.Repeat("x", 32), DataDir: t.TempDir(), ObjectStorage: objectStorageConfig{DirectUpload: true, ReadFirst: true}}.defaults()}
	uid, token := uploadTestToken(t, a, "pilot")
	_, other := uploadTestToken(t, a, "local")
	a.cfg.ObjectStorage.PilotUserID = fmt.Sprint(uid)
	clip, err := os.ReadFile("testdata/seed/clip-0.mp4")
	must(err)
	a.cfg.MaxMediaBytes = int64(len(clip))
	hash := fmt.Sprintf("%x", md5.Sum(clip))
	router := a.router()
	send := func(method, path, body, who, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if who != "" {
			r.Header.Set("Authorization", "Bearer "+who)
		}
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, status int, fragment string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), fragment) {
			t.Fatalf("want %d %q, got %d", status, fragment, w.Code)
		}
	}
	for _, who := range []string{"", other, token} {
		check(send("GET", "/capabilities?upload=1", "", who, ""), 200, fmt.Sprintf(`"directVideoUpload":%t`, who == token))
	}
	local := fmt.Sprintf(`{"size":%d,"md5":%q,"chunks":1}`, len(clip), hash)
	init := func(digest string) *httptest.ResponseRecorder {
		return send("POST", "/s3/multipart", fmt.Sprintf(`{"metadata":{"size":"%d","md5":%q}}`, len(clip), digest), token, "")
	}
	session := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		check(w, 200, "uploadId")
		var data struct{ UploadID string }
		must(json.Unmarshal(w.Body.Bytes(), &data))
		return "/s3/multipart/" + data.UploadID
	}
	check(send("POST", "/uploads", local, token, ""), 409, "direct_upload_required")
	// One global slot, two backends and two accounts. Only one can win.
	kinds := make(chan bool, 2)
	kinds <- true
	kinds <- false
	var winners, refused int
	for _, reply := range concurrentRequests(2, func() *httptest.ResponseRecorder {
		if <-kinds {
			return init(hash)
		}
		return send("POST", "/uploads", local, other, "")
	}) {
		switch reply.Code {
		case 200:
			winners++
			check(send("DELETE", session(reply), "", token, ""), 204, "")
		case 201:
			winners++
			must(db.Model(&Upload{}).Where("published = 0").Update("created_at", time.Now().Add(-48*time.Hour)).Error)
		case 507:
			check(reply, 507, "media_capacity_reached")
			refused++
		default:
			t.Fatalf("mixed admission returned %d", reply.Code)
		}
	}
	if winners != 1 || refused != 1 {
		t.Fatalf("mixed admissions: winners=%d refused=%d", winners, refused)
	}
	path := session(init(hash))
	if session(init(hash)) != path {
		t.Fatal("lost resumable upload")
	}
	check(send("GET", path+"/1", "", other, ""), 404, "upload_not_found")
	check(send("POST", "/uploads", local, other, ""), 507, "media_capacity_reached")
	check(send("DELETE", path, "", token, ""), 204, "")
	localInit := send("POST", "/uploads", local, other, "")
	check(localInit, 201, "chunkSize")
	check(init(hash), 507, "media_capacity_reached")
	must(db.Model(&Upload{}).Where("published = 0").Update("created_at", time.Now().Add(-48*time.Hour)).Error)
	upload := func(digest string) string {
		path := session(init(digest))
		w := send("GET", path+"/1", "", token, "")
		check(w, 200, "url")
		var signed struct{ URL string }
		must(json.Unmarshal(w.Body.Bytes(), &signed))
		req, err := http.NewRequestWithContext(t.Context(), "PUT", signed.URL, bytes.NewReader(clip))
		must(err)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal("signed PUT failed")
		}
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatal("signed PUT status", response.StatusCode)
		}
		check(send("GET", path, "", token, ""), 200, "ETag")
		part := response.Header.Get("ETag")
		body := fmt.Sprintf(`{"parts":[{"PartNumber":1,"ETag":%q}]}`, part)
		check(send("POST", path+"/complete", body, token, ""), 200, "location")
		check(send("POST", path+"/complete", body, token, ""), 200, "location")
		id := filepath.Base(path)
		must(db.Model(&ObjectUpload{}).Where("id = ?", id).Update("verify_after", time.Now().Add(-time.Minute)).Error)
		must(a.verifyNextObject(t.Context()))
		return id
	}
	bad := upload(strings.Repeat("0", 32))
	check(send("GET", "/object-uploads/"+bad, "", token, ""), 200, "file_checksum_mismatch")
	id := upload(hash)
	var row ObjectUpload
	must(db.Take(&row, "id = ?", id).Error)
	if row.State != objectReady {
		t.Fatal(row.State)
	}
	t.Cleanup(func() { _ = store.delete(context.Background(), objectMediaBucket, row.MediaKey) })
	post := func(title, cover string) *httptest.ResponseRecorder {
		return send("POST", "/videos", fmt.Sprintf(`{"uploadId":%q,"uploadBackend":"object","title":%q,"coverId":%q}`, id, title, cover), token, id)
	}
	check(post("sample", uuid.NewString()+".jpg"), 400, "cover_not_found")
	for _, table := range []string{"video", "outboxes", "object_media"} {
		var n int64
		must(db.Table(table).Count(&n).Error)
		if n != 0 {
			t.Fatalf("rollback leaked %s", table)
		}
	}
	var v Video
	created := 0
	for _, w := range concurrentRequests(4, func() *httptest.ResponseRecorder { return post("sample #test", "") }) {
		if w.Code == 201 {
			created++
		} else {
			check(w, 200, row.MediaKey)
		}
		var result Video
		must(json.Unmarshal(w.Body.Bytes(), &result))
		if result.ID == 0 || v.ID != 0 && v.ID != result.ID {
			t.Fatal("different publication IDs")
		}
		v = result
	}
	if created != 1 {
		t.Fatal("publication count", created)
	}
	oldBody := fmt.Sprintf(`{"uploadId":%q,"uploadBackend":"object","title":"sample #test"}`, id)
	check(send("POST", "/videos", oldBody, token, ""), 200, row.MediaKey)
	check(send("POST", "/videos", oldBody, other, id), 404, "upload_not_found")
	check(post("changed", ""), 409, "idempotency_conflict")
	check(post("sample #test", ""), 200, fmt.Sprintf(`"id":%d`, v.ID))
	for _, table := range []string{"video", "video_stat", "video_tags", "outboxes", "object_media"} {
		var n int64
		must(db.Table(table).Count(&n).Error)
		if n != 1 {
			t.Fatalf("%s count %d", table, n)
		}
	}
	must(db.Model(&ObjectUpload{}).Where("id <> ''").Update("expires_at", time.Now().Add(-time.Hour)).Error)
	must(a.cleanupObjectUploads(t.Context()))
	check(post("sample #test", ""), 200, row.MediaKey)
	if a.stagedObjectMatches(t.Context(), row) {
		t.Fatal("staging survived cleanup")
	}
	first, second := t.TempDir(), t.TempDir()
	if err := backupObjectMedia(t.Context(), db, nil, first, ""); err == nil {
		t.Fatal("backup skipped registered media without credentials")
	}
	must(backupObjectMedia(t.Context(), db, store, first, ""))
	must(backupObjectMedia(t.Context(), db, store, second, first))
	data, err := os.ReadFile(filepath.Join(second, "media", row.MediaKey))
	must(err)
	if !bytes.Equal(data, clip) {
		t.Fatal("wrong backup data")
	}
	must(store.delete(t.Context(), objectMediaBucket, row.MediaKey))
	a.cfg.DataDir = second
	read := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", v.PlayURL, nil)
		r.Header.Set("Range", "bytes=0-63")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	if w := read(); w.Code != 206 || !bytes.Equal(w.Body.Bytes(), clip[:64]) {
		t.Fatal("missing local fallback", w.Code)
	}
	must(migrateObjectMedia(t.Context(), db, store, filepath.Join(second, "media"), true))
	redirect := read()
	if redirect.Code != 307 {
		t.Fatal("expected object redirect", redirect.Code)
	}
	r, err := http.NewRequest("GET", redirect.Header().Get("Location"), nil)
	must(err)
	r.Header.Set("Range", "bytes=0-63")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal("signed GET failed")
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	must(err)
	if resp.StatusCode != 206 || !bytes.Equal(got, clip[:64]) {
		t.Fatal("wrong signed range")
	}
}
