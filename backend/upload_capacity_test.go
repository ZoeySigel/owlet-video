package main

import (
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
)

// Independent routers sharing only MySQL and the staging directory must not
// each grant the last available bytes, even to different accounts.
func TestUploadCapacityReservation(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	cfg := Config{JWTSecret: strings.Repeat("r", 32), DataDir: t.TempDir(), MaxMediaBytes: 10}.defaults()
	if free, err := freeBytes(cfg.DataDir); err == nil && free < diskReserve+10 {
		t.Skip("test filesystem below disk reserve")
	}
	newAPI := func() *App { return &App{db: db, core: &coreServices{}, cfg: cfg} }
	app := newAPI()
	routers := []http.Handler{app.router(), newAPI().router()}
	tokens := map[uint]string{}
	type candidate struct {
		token  string
		router http.Handler
	}
	attempts := make(chan candidate, 8)
	for i := range cap(attempts) {
		id, token := uploadTestToken(t, app, fmt.Sprintf("uploader_%d", i))
		tokens[id] = token
		attempts <- candidate{token, routers[i%2]}
	}
	post := func(r http.Handler, token, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	const body = `{"size":10,"chunks":1,"md5":"11111111111111111111111111111111"}`
	var granted []string
	for _, w := range concurrentRequests(cap(attempts), func() *httptest.ResponseRecorder {
		x := <-attempts
		return post(x.router, x.token, "uploads", body)
	}) {
		switch w.Code {
		case 201:
			var result struct{ ID string }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.ID == "" {
				t.Fatal(w.Body)
			}
			granted = append(granted, result.ID)
		case 507:
			if !strings.Contains(w.Body.String(), "media_capacity_reached") {
				t.Fatal(w.Body)
			}
		default:
			t.Fatalf("unexpected init result: %d %s", w.Code, w.Body)
		}
	}
	if len(granted) != 1 {
		t.Fatalf("one upload fits, granted %d", len(granted))
	}
	var rows []Upload
	if err := db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].ID != granted[0] || rows[0].Size != 10 {
		t.Fatalf("reservations: %+v %v", rows, err)
	}
	u := rows[0]
	owner := tokens[u.UserID]
	api := newAPI().router()
	if w := post(api, owner, "uploads", body); w.Code != 201 || !strings.Contains(w.Body.String(), u.ID) {
		t.Fatalf("resume after restart: %d %s", w.Code, w.Body)
	}
	other := strings.Replace(body, "1111", "2222", 1)
	if w := post(api, owner, "uploads", other); w.Code != 507 {
		t.Fatalf("second file: %d %s", w.Code, w.Body)
	}

	// Completion leaves the reservation in place. Expiry releases it even
	// before physical cleanup, so the old file must no longer be publishable.
	path := filepath.Join(cfg.DataDir, u.ID+".mp4")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&u).Updates(map[string]any{"completed": true, "stored_path": path}).Error; err != nil {
		t.Fatal(err)
	}
	if w := post(api, owner, "uploads", other); w.Code != 507 {
		t.Fatalf("completed upload lost reservation: %d %s", w.Code, w.Body)
	}
	if err := db.Model(&u).Update("created_at", time.Now().Add(-uploadTTL-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if w := post(api, owner, "uploads", body); w.Code != 201 || strings.Contains(w.Body.String(), u.ID) {
		t.Fatalf("reclaim expired space: %d %s", w.Code, w.Body)
	}
	if w := post(api, owner, "videos", fmt.Sprintf(`{"uploadId":%q,"title":"too late"}`, u.ID)); w.Code != 410 || !strings.Contains(w.Body.String(), "upload_expired") {
		t.Fatalf("late publish: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expired staging removed prematurely: %v", err)
	}
	if err := db.Model(&u).Update("created_at", time.Now().Add(-3*uploadTTL)).Error; err != nil {
		t.Fatal(err)
	}
	if err := app.cleanupUploads(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("stale file was not cleaned")
	}
	if w := post(api, owner, "uploads", other); w.Code != 507 {
		t.Fatalf("cleanup freed active reservation: %d %s", w.Code, w.Body)
	}
}

// A publish admitted just before expiry may commit after it. Probe the lock
// from a second connection without sleeps or timing assumptions.
func TestPublicationProtectsReservationUntilCommit(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	u := Upload{ID: uuid.NewString(), UserID: 1, Size: 10, Chunks: 1, Completed: true}
	if err := db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	defer tx.Rollback()
	if _, err := lockPublishUpload(tx, u.ID, u.UserID); err != nil {
		t.Fatal(err)
	}
	probe := db.Begin()
	defer probe.Rollback()
	var id string
	if err := probe.Raw("SELECT id FROM core_migrations WHERE id=? FOR SHARE NOWAIT", coreBaseline).Row().Scan(&id); err != nil {
		t.Fatalf("blocked independent publisher: %v", err)
	}
	exclusive := func() error {
		return probe.Raw("SELECT id FROM core_migrations WHERE id=? FOR UPDATE NOWAIT", coreBaseline).Row().Scan(&id)
	}
	var blocked *driver.MySQLError
	if err := exclusive(); !errors.As(err, &blocked) || blocked.Number != 3572 {
		t.Fatalf("admission should conflict with publisher, got %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := exclusive(); err != nil {
		t.Fatalf("admission still blocked after commit: %v", err)
	}
}

func TestChunkCannotFinishAfterReservationExpiry(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, core: &coreServices{}, cfg: Config{JWTSecret: strings.Repeat("s", 32), DataDir: root}.defaults()}
	uid, token := uploadTestToken(t, a, "late_uploader")
	u := Upload{ID: uuid.NewString(), UserID: uid, Size: 2, Chunks: 1, FileMD5: fmt.Sprintf("%x", md5.Sum([]byte("ab")))}
	if err := db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	router := a.router()
	reader, writer := io.Pipe()
	defer writer.Close()
	req := httptest.NewRequest("PUT", "/api/v1/uploads/"+u.ID+"/chunks/0", reader)
	req.ContentLength = u.Size
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Chunk-MD5", u.FileMD5)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		defer reader.Close()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		done <- w
	}()
	// The first write returns only once the initial state check passed.
	if _, err := io.WriteString(writer, "a"); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&u).Update("created_at", time.Now().Add(-2*uploadTTL)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "b"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if w := <-done; w.Code != 410 || !strings.Contains(w.Body.String(), "upload_expired") {
		t.Fatalf("late chunk: %d %s", w.Code, w.Body)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "tmp")); err != nil || len(entries) != 0 {
		t.Fatalf("staged chunk survived: %v %v", entries, err)
	}
}
