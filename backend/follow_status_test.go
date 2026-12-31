package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

type followFixture struct {
	app           *App
	video         Video
	viewer        uint
	first, second []*http.Cookie
	path          string
}

func newFollowFixture(t *testing.T) followFixture {
	t.Helper()
	a := integrationApp(t)
	v := fixtureVideos(t, a, 1)[0]
	viewer := fixtureVideos(t, a, 1)[0].UserID
	other := fixtureVideos(t, a, 1)[0].UserID
	first, _ := sessionFixture(t, a, viewer)
	second, _ := sessionFixture(t, a, other)
	t.Cleanup(func() {
		a.db.Exec("DELETE FROM user_follow WHERE target_user_id=?", v.UserID)
		a.db.Exec("DELETE FROM user_relation_stat WHERE user_id IN ?", []uint{viewer, other, v.UserID})
		for _, id := range []uint{viewer, other} {
			a.redis.Del(context.Background(), fmt.Sprintf("feed:following:inbox:v1:%d", id),
				fmt.Sprintf("feed:following:inbox:v2:%d", id))
		}
	})
	return followFixture{a, v, viewer, first, second, fmt.Sprintf("/api/v1/users/%d/follow", v.UserID)}
}

func TestFollowStatus(t *testing.T) {
	f := newFollowFixture(t)
	router := f.app.router()
	send := func(method string, cookies []*http.Cookie, expected string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, f.path, nil)
		if len(cookies) > 0 {
			req.AddCookie(cookies[0])
		}
		if expected != "" {
			req.Header.Set("X-Owlet-Viewer", expected)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	assertState := func(w *httptest.ResponseRecorder, want bool) {
		t.Helper()
		var result struct {
			Following *bool
			Followers *int
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Following == nil || *result.Following != want {
			t.Fatalf("want following=%t, got %d %s", want, w.Code, w.Body)
		}
		if result.Followers != nil && ((want && *result.Followers != 1) || (!want && *result.Followers != 0)) {
			t.Fatalf("incorrect follower count in write response: %s", w.Body)
		}
	}
	if w := send("GET", nil, ""); w.Code != 401 {
		t.Fatalf("anonymous read: %d", w.Code)
	}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if w := send(method, f.second, fmt.Sprint(f.viewer)); w.Code != 409 {
			t.Fatalf("changed viewer %s: %d", method, w.Code)
		}
	}
	for id, code := range map[uint]int{0: 400, f.viewer: 403, 1 << 52: 404} {
		if w := callAPI(f.app, "GET", fmt.Sprintf("/api/v1/users/%d/follow", id), "", f.first); w.Code != code {
			t.Fatalf("target %d: got %d want %d", id, w.Code, code)
		}
	}
	w := send("GET", f.first, "")
	assertState(w, false)
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("status must not enter shared caches")
	}
	for _, method := range []string{"DELETE", "PUT", "DELETE", "PUT"} {
		active := method == "PUT"
		for _, w := range concurrentRequests(3, func() *httptest.ResponseRecorder { return send(method, f.first, "") }) {
			assertState(w, active)
		}
		assertState(send("GET", f.first, ""), active)
		assertState(send("GET", f.second, ""), false)
		var counts struct{ Following, Followers int }
		if err := f.app.db.Raw(`SELECT a.following_count AS following, b.follower_count AS followers
            FROM user_relation_stat a JOIN user_relation_stat b ON b.user_id=? WHERE a.user_id=?`, f.video.UserID, f.viewer).Scan(&counts).Error; err != nil {
			t.Fatal(err)
		}
		want := 0
		if active {
			want = 1
		}
		if counts.Following != want || counts.Followers != want {
			t.Fatalf("%s counts: %+v", method, counts)
		}
	}
	var n int64
	if err := f.app.db.Table("user_message").Where("user_id=? AND actor_id=? AND type='FOLLOW'", f.video.UserID, f.viewer).Count(&n).Error; err != nil || n != 1 {
		t.Fatal("follow notification count", n, err)
	}
	if err := f.app.db.Table("account").Where("id=?", f.video.UserID).Update("status", 2).Error; err != nil {
		t.Fatal(err)
	}
	if w := send("GET", f.first, ""); w.Code != 404 {
		t.Fatalf("disabled target: %d", w.Code)
	}
}

func TestFollowCacheUnavailable(t *testing.T) {
	f := newFollowFixture(t)
	// The relation transaction commits before the optional Redis backfill.
	if err := f.app.redis.Close(); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"PUT", "GET"} {
		w := callAPI(f.app, method, f.path, "", f.first)
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"following":true`)) {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
	}
	author, _ := sessionFixture(t, f.app, f.video.UserID)
	if w := callAPI(f.app, "GET", "/api/v1/notifications/unread", "", author); w.Code != 200 || w.Body.String() != `{"count":1}` {
		t.Fatal("missing follow notification", w.Code, w.Body)
	}
}

func TestFollowBrowser(t *testing.T) {
	if os.Getenv("OWLET_FOLLOW_BROWSER") != "1" {
		t.Skip("opt-in Playwright test")
	}
	if _, err := os.Stat("../frontend/out/index.html"); err != nil {
		t.Fatal("run npm run build in frontend first")
	}
	f := newFollowFixture(t)
	mux := http.NewServeMux()
	mux.Handle("/api/", f.app.router())
	mux.Handle("/", http.FileServer(http.Dir("../frontend/out")))
	server := httptest.NewServer(mux)
	defer server.Close()
	// Pass only these two ephemeral test sessions over stdin, never on the command line.
	sessions, _ := json.Marshal([]string{f.first[0].Value, f.second[0].Value})
	cmd := exec.CommandContext(t.Context(), "node", "../frontend/scripts/test-follow.mjs", server.URL, fmt.Sprint(f.video.UserID), fmt.Sprint(f.viewer))
	cmd.Stdin = bytes.NewReader(sessions)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}
