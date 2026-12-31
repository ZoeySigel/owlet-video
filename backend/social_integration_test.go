package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestHTTPErrorDoesNotLeakDriverText(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	coreError(c, errors.New("invalid connection details: private"))
	if w.Code != 503 || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("leaked driver error: %d %s", w.Code, w.Body)
	}
}

// The old Redis-first path could overcount PUT or forget DELETE after eviction.
// The API must also handle imported counters without having run a worker.
func TestActionsAfterEvictionAndConcurrentReplay(t *testing.T) {
	a := integrationApp(t)
	video := fixtureVideos(t, a, 1)[0]
	cookies, _ := sessionFixture(t, a, video.UserID)
	base := fmt.Sprintf("/api/v1/videos/%d", video.ID)
	router := a.router()
	send := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, base+path, nil)
		req.AddCookie(cookies[0])
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	if w := send("PUT", "/favorite"); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	for _, method := range []string{"PUT", "DELETE"} {
		if err := a.redis.Del(t.Context(), fmt.Sprintf("interaction:action:v1:%d:%d:like", video.UserID, video.ID), fmt.Sprintf("video:stat:v2:%d", video.ID)).Err(); err != nil {
			t.Fatal(err)
		}
		results := make(chan *httptest.ResponseRecorder, 6)
		for range cap(results) {
			go func() { results <- send(method, "/like") }()
		}
		expected := video.LikesCount
		if method == "PUT" {
			expected++
		}
		for range cap(results) {
			w := <-results
			var response struct {
				Liked                      bool
				LikesCount, FavoritesCount int64
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Liked != (method == "PUT") || response.LikesCount != expected || response.FavoritesCount != 1 {
				t.Fatalf("%s: %d %s", method, w.Code, w.Body)
			}
		}
		if w := send("GET", "/like"); w.Code != 200 || w.Body.String() != fmt.Sprintf(`{"liked":%t}`, method == "PUT") {
			t.Fatalf("immediate read: %d %s", w.Code, w.Body)
		}
	}
}

func TestFollowMessageAndNotificationStream(t *testing.T) {
	a := integrationApp(t)
	viewer := fixtureVideos(t, a, 1)[0].UserID
	videos := fixtureVideos(t, a, 22)
	author := videos[0].UserID
	from, _ := sessionFixture(t, a, viewer)
	to, _ := sessionFixture(t, a, author)
	t.Cleanup(func() {
		a.db.Exec("DELETE FROM user_follow WHERE user_id=?", viewer)
		a.db.Exec("DELETE FROM user_relation_stat WHERE user_id IN ?", []uint{viewer, author})
		a.db.Exec("DELETE FROM messages WHERE sender_id=?", viewer)
		a.redis.Del(context.Background(), fmt.Sprintf("feed:following:inbox:v2:%d", viewer))
	})
	stop := make(chan struct{})
	a.stopping = stop
	server := httptest.NewServer(a.router())
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/notifications/stream", nil)
	req.AddCookie(to[0])
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	scanner := bufio.NewScanner(res.Body)
	refresh := func() {
		t.Helper()
		for scanner.Scan() {
			if scanner.Text() == "data: refresh" {
				return
			}
		}
		t.Fatalf("missing notification before polling interval: %v", scanner.Err())
	}
	refresh()
	change := func(method string) {
		t.Helper()
		if w := callAPI(a, method, fmt.Sprintf("/api/v1/users/%d/follow", author), "", from); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	feed := func(n int) {
		t.Helper()
		w := callAPI(a, "GET", "/api/v1/videos?sort=following", "", from)
		var result struct{ Items []Video }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != n {
			t.Fatalf("want %d following entries, got %d (HTTP %d)", n, len(result.Items), w.Code)
		}
	}
	change("PUT")
	refresh()
	for path, want := range map[string]uint{
		fmt.Sprintf("/api/v1/users/%d/followers", author): viewer,
		fmt.Sprintf("/api/v1/users/%d/following", viewer): author,
	} {
		var users []User
		if w := callAPI(a, "GET", path, "", nil); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &users) != nil || len(users) != 1 || users[0].ID != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	feed(20)
	if w := callAPI(a, "GET", "/api/v1/notifications/unread", "", to); w.Code != 200 || w.Body.String() != `{"count":1}` {
		t.Fatalf("unread: %s", w.Body)
	}
	if w := callAPI(a, "PATCH", "/api/v1/notifications/read", "{}", to); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	refresh()
	if w := callAPI(a, "POST", fmt.Sprintf("/api/v1/messages/%d", author), `{"body":"hello"}`, from); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	w := callAPI(a, "GET", "/api/v1/messages", "", to)
	var peers []User
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &peers) != nil || len(peers) != 1 || peers[0].ID != viewer {
		t.Fatalf("conversations: %d %s", w.Code, w.Body)
	}
	change("DELETE")
	feed(0)
	close(stop)
	for scanner.Scan() {
	}
	if err := scanner.Err(); err != nil {
		t.Fatal("stream did not drain on shutdown", err)
	}
}

func TestMentionRecipientsAreUniqueAndExcludeTheSender(t *testing.T) {
	a := integrationApp(t)
	video := fixtureVideos(t, a, 1)[0]
	user := User{Username: fmt.Sprintf("recipient%d", video.ID), PasswordHash: "not-a-login"}
	if err := a.createCoreUser(a.db, &user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.db.Exec("DELETE FROM user_message WHERE user_id = ?", user.ID)
		a.db.Exec("DELETE FROM account WHERE id = ?", user.ID)
	})
	if err := a.db.Table("account").Where("id = ?", video.UserID).Update("account", fmt.Sprintf("writer%d", video.ID)).Error; err != nil {
		t.Fatal(err)
	}
	cookies, _ := sessionFixture(t, a, video.UserID)
	body := fmt.Sprintf(`{"body":"@%s @%s @writer%d"}`, user.Username, user.Username, video.ID)
	w := callAPI(a, "POST", fmt.Sprintf("/api/v1/videos/%d/comments", video.ID), body, cookies)
	if w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	var mentions []Notification
	if err := a.db.Where("video_id = ? AND kind = 'mention'", video.ID).Find(&mentions).Error; err != nil {
		t.Fatal(err)
	}
	if len(mentions) != 1 || mentions[0].UserID != user.ID || mentions[0].ActorID != video.UserID {
		t.Fatalf("mentions: %+v", mentions)
	}
}
