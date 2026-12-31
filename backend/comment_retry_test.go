package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCommentRetry(t *testing.T) {
	a := integrationApp(t)
	videos := fixtureVideos(t, a, 2)
	author := videos[0].UserID
	viewer := fixtureVideos(t, a, 1)[0].UserID
	first, _ := sessionFixture(t, a, viewer)
	second, _ := sessionFixture(t, a, author)
	router := a.router()
	post := func(cookie *http.Cookie, video uint, body, key string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(map[string]string{"body": body})
		req := httptest.NewRequest("POST", fmt.Sprintf("/api/v1/videos/%d/comments", video), bytes.NewReader(data))
		req.AddCookie(cookie)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	check := func(w *httptest.ResponseRecorder, uid uint, count int) uint {
		t.Helper()
		var result struct {
			Comment
			CommentsCount int `json:"commentsCount"`
		}

		if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == 0 || result.UserID != uid || result.VideoID != videos[0].ID || result.Body != "hello" {
			t.Fatalf("unexpected comment: %d %s", w.Code, w.Body)
		}
		if result.CommentsCount != count {
			t.Errorf("count = %d, want %d", result.CommentsCount, count)
		}
		return result.ID
	}
	replies := concurrentRequests(4, func() *httptest.ResponseRecorder { return post(first[0], videos[0].ID, " hello ", "retry") })
	id := check(replies[0], viewer, 1)
	for _, w := range replies[1:] {
		if check(w, viewer, 1) != id {
			t.Fatal("concurrent retry created another comment")
		}
	}
	for _, w := range []*httptest.ResponseRecorder{
		post(first[0], videos[0].ID, "changed", "retry"),
		post(first[0], videos[1].ID, "hello", "retry"),
	} {
		if w.Code != 409 || !strings.Contains(w.Body.String(), "comment_idempotency_conflict") || strings.Contains(w.Body.String(), "hello") {
			t.Errorf("conflict returned %d %s", w.Code, w.Body)
		}
	}
	if check(post(second[0], videos[0].ID, "hello", "retry"), author, 2) == id {
		t.Fatal("key shared between viewers")
	}
	if check(post(first[0], videos[0].ID, "hello", "retry"), viewer, 2) != id {
		t.Fatal("trimmed replay changed ID")
	}
	for i, v := range videos {
		var rows int64
		var count int
		if err := a.db.Table("interaction_comment").Where("video_id = ?", v.ID).Count(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if err := a.db.Table("video_stat").Where("video_id = ?", v.ID).Pluck("comment_count", &count).Error; err != nil {
			t.Fatal(err)
		}
		if count != []int{2, 0}[i] || int(rows) != count {
			t.Fatalf("video %d rows=%d count=%d", v.ID, rows, count)
		}
	}
	var notifications int64
	if err := a.db.Table("user_message").Where("user_id = ? AND type = ?", author, "COMMENT").Count(&notifications).Error; err != nil || notifications != 1 {
		t.Fatalf("notifications=%d err=%v", notifications, err)
	}
	if w := callAPI(a, "DELETE", fmt.Sprintf("/api/v1/comments/%d", id), "", first); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := post(first[0], videos[0].ID, "hello", "retry"); w.Code != 404 {
		t.Fatalf("deleted replay: %d %s", w.Code, w.Body)
	}
	// Older clients omit the header and can intentionally repeat a comment.
	if check(post(second[0], videos[0].ID, "hello", ""), author, 2) == check(post(second[0], videos[0].ID, "hello", ""), author, 3) {
		t.Fatal("keyless requests were combined")
	}
}

func TestCommentRetryBrowser(t *testing.T) {
	if os.Getenv("OWLET_COMMENT_BROWSER") != "1" {
		t.Skip("opt-in Playwright test")
	}
	if _, err := os.Stat("../frontend/out/index.html"); err != nil {
		t.Fatal("run npm run build in frontend first")
	}
	a := integrationApp(t)
	video := fixtureVideos(t, a, 1)[0]
	cookies, _ := sessionFixture(t, a, video.UserID)
	mux := http.NewServeMux()
	mux.Handle("/api/", a.router())
	mux.Handle("/", http.FileServer(http.Dir("../frontend/out")))
	server := httptest.NewServer(mux)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), "node", "../frontend/scripts/test-comment-retry.mjs", server.URL, fmt.Sprint(video.ID))
	cmd.Stdin = strings.NewReader(cookies[0].Value)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}
