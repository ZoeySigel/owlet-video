package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func stagePublication(t *testing.T, a *App, uid uint) Upload {
	t.Helper()
	id := uuid.NewString()
	path := filepath.Join(a.cfg.DataDir, "tmp", id+".mp4")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("clip"), 0600); err != nil {
		t.Fatal(err)
	}
	u := Upload{ID: id, UserID: uid, Completed: true, StoredPath: path, Size: 4, Chunks: 1}
	if err := a.db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	return u
}

func postPublication(router http.Handler, token, body string, keys ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/v1/videos", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	for _, key := range keys {
		req.Header.Add("Idempotency-Key", key)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestPublishIdempotency(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	cfg := Config{JWTSecret: strings.Repeat("s", 32), DataDir: t.TempDir()}.defaults()
	a := &App{db: db, core: &coreServices{}, cfg: cfg}
	uid, token := uploadTestToken(t, a, "retry_publisher")
	otherID, otherToken := uploadTestToken(t, a, "other_publisher")
	router := a.router()
	u := stagePublication(t, a, uid)
	coverID := uuid.NewString() + ".png"
	cover := filepath.Join(cfg.DataDir, coverDir(uid), coverID)
	if err := os.MkdirAll(filepath.Dir(cover), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cover, []byte("cover"), 0600); err != nil {
		t.Fatal(err)
	}

	body := fmt.Sprintf(`{"uploadId":%q,"title":"  #Owlet ","description":"demo","coverId":%q}`, u.ID, coverID)
	const key = "Publish-1"
	check := func(w *httptest.ResponseRecorder, status int, contains string) {
		t.Helper()
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("want %d %q, got %d %s", status, contains, w.Code, w.Body)
		}
	}

	check(postPublication(router, token, body, key, key), 400, "invalid_idempotency_key")
	check(postPublication(router, token, body, strings.Repeat("x", 129)), 400, "invalid_idempotency_key")

	// One writer commits. All waiters must succeed even if cleanup already ran.
	created := 0
	var id uint
	for _, w := range concurrentRequests(8, func() *httptest.ResponseRecorder {
		return postPublication(router, token, body, key)
	}) {
		if w.Code == 201 {
			created++
		} else {
			check(w, 200, "#Owlet")
		}
		var v Video
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.ID == 0 || (id != 0 && v.ID != id) || v.UserID != uid ||
			v.PlayURL != "/media/videos/"+u.ID+".mp4" || v.CoverURL != "/media/covers/"+coverID {
			t.Fatalf("inconsistent response %s (%v)", w.Body, err)
		}
		id = v.ID
	}
	if created != 1 {
		t.Fatalf("created %d times", created)
	}
	for _, path := range []string{u.StoredPath, cover} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("source %s still present: %v", path, err)
		}
	}

	// Rebuild the API after losing the original response. No process-local state.
	router = (&App{db: db, core: &coreServices{}, cfg: cfg}).router()
	check(postPublication(router, token, strings.Replace(body, "  #Owlet ", "#Owlet", 1), key), 200, fmt.Sprintf(`"id":%d,`, id))
	check(postPublication(router, otherToken, body, key), 404, "upload_not_found")
	check(postPublication(router, token, body), 404, "upload_not_found")
	check(postPublication(router, token, body, "another"), 404, "upload_not_found")
	for _, changed := range []string{
		strings.Replace(body, "#Owlet", "other", 1),
		strings.Replace(body, "demo", "Demo", 1),
		strings.Replace(body, coverID, "", 1),
	} {
		check(postPublication(router, token, changed, key), 409, "idempotency_conflict")
	}
	for table, want := range map[string]int64{"video": 1, "video_stat": 1, "video_tags": 1, "outboxes": 1} {
		var n int64
		if err := db.Table(table).Count(&n).Error; err != nil || n != want {
			t.Fatalf("%s count=%d, want %d (%v)", table, n, want, err)
		}
	}

	if err := db.Table("video").Where("id=?", id).Update("title", "moderated").Error; err != nil {
		t.Fatal(err)
	}
	check(postPublication(router, token, body, key), 409, "idempotency_conflict")
	for _, status := range []int{3, 4} {
		if err := db.Table("video").Where("id=?", id).Update("status", status).Error; err != nil {
			t.Fatal(err)
		}
		check(postPublication(router, token, body, key), 404, "upload_not_found")
	}
	// Keys belong to the author. Identical keys on different accounts are independent.
	other := stagePublication(t, a, otherID)
	check(postPublication(router, otherToken, fmt.Sprintf(`{"uploadId":%q,"title":"other"}`, other.ID), key), 201, other.ID)
}

func TestPublishKeyRace(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, core: &coreServices{}, cfg: Config{JWTSecret: strings.Repeat("s", 32), DataDir: t.TempDir()}.defaults()}
	uid, token := uploadTestToken(t, a, "key_race")
	router := a.router()
	first, second := stagePublication(t, a, uid), stagePublication(t, a, uid)
	send := func(u Upload, key string) *httptest.ResponseRecorder {
		return postPublication(router, token, fmt.Sprintf(`{"uploadId":%q,"title":"clip"}`, u.ID), key)
	}
	// A failed filesystem operation rolls back the key, video and outbox together.
	dest := filepath.Join(a.cfg.DataDir, "media", "videos", first.ID+".mp4")
	if err := os.MkdirAll(dest, 0700); err != nil {
		t.Fatal(err)
	}
	if w := send(first, "race"); w.Code != 500 || !strings.Contains(w.Body.String(), "storage_error") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}

	choices := make(chan Upload, 2)
	choices <- first
	choices <- second
	var winner string
	for _, w := range concurrentRequests(2, func() *httptest.ResponseRecorder { return send(<-choices, "race") }) {
		switch w.Code {
		case 201:
			if winner != "" {
				t.Fatal("two different uploads committed with one key")
			}
			winner = w.Body.String()
		case 409:
			if !strings.Contains(w.Body.String(), "idempotency_conflict") {
				t.Fatal(w.Body)
			}
		default:
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if winner == "" {
		t.Fatal("no committed upload")
	}
	loser := first
	if strings.Contains(winner, first.ID) {
		loser = second
	}
	if _, err := os.Stat(loser.StoredPath); err != nil {
		t.Fatal("loser lost its staged file", err)
	}
	// Exercise the production GORM translation as well as the raw MySQL error above.
	db.Config.TranslateError = true
	if w := send(loser, "race"); w.Code != 409 {
		t.Fatalf("reused key: %d %s", w.Code, w.Body)
	}
	if w := send(loser, "Race"); w.Code != 201 {
		t.Fatalf("case-distinct key: %d %s", w.Code, w.Body)
	}
	var n int64
	if err := db.Model(&Outbox{}).Count(&n).Error; err != nil || n != 2 {
		t.Fatalf("outbox count=%d (%v)", n, err)
	}
}

func TestPublicationKey(t *testing.T) {
	if key, ok := publicationKey(nil); !ok || key != nil {
		t.Fatal("missing header must preserve unkeyed publication")
	}
	for _, values := range [][]string{{""}, {"a", "b"}, {"a,b"}, {"a b"}, {"é"}, {strings.Repeat("x", 129)}} {
		if _, ok := publicationKey(values); ok {
			t.Errorf("accepted ambiguous or invalid key %q", values)
		}
	}
	for _, raw := range []string{"a.B:c_9-0", strings.Repeat("x", 128)} {
		if key, ok := publicationKey([]string{raw}); !ok || key == nil || len(*key) > 128 {
			t.Errorf("invalid storage for %q", raw)
		}
	}
}
