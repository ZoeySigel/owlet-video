package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	domainfeed "github.com/ZoeySigel/owlet-video/backend/internal/domain/feed"
)

// Replaying an offset on a rebuilt ranking would repeat the last item of page
// one and skip the video that moved to the top between requests.
func TestHotFeedSnapshotExpiry(t *testing.T) {
	a := integrationApp(t)
	videos := fixtureVideos(t, a, 21)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	bucket := "feed:hot:minute:v1:" + at.Format("200601021504")
	for i, v := range videos {
		if err := a.core.cache.AddHotScore(ctx, int64(v.ID), 1000-i, at); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.redis.ZRem(context.Background(), bucket, fmt.Sprintf("%020d", v.ID)) })
	}

	router := a.router()
	const home = "/api/v1/videos?sort=hot"
	get := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status {
			t.Fatalf("wanted %d, got %d: %.500s", status, w.Code, w.Body.String())
		}
		return w
	}
	type page struct {
		Items      []Video
		NextCursor string
	}
	load := func(path string) page {
		t.Helper()
		var p page
		if err := json.Unmarshal(get(path, 200).Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first := load(home)
	if len(first.Items) != 20 || first.Items[19].ID != videos[19].ID || first.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	path := home + "&cursor=" + first.NextCursor
	keyFor := func(token string) string {
		t.Helper()
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			t.Fatal(err)
		}
		var cursor struct {
			End time.Time `json:"window_end"`
		}
		if err := json.Unmarshal(raw, &cursor); err != nil || cursor.End.IsZero() {
			t.Fatalf("bad window cursor: %s", raw)
		}
		key := fmt.Sprintf("feed:hot:window:v2:%d", cursor.End.Unix())
		t.Cleanup(func() { a.redis.Del(context.Background(), key, key+":id") })
		return key
	}
	key := keyFor(first.NextCursor)
	if err := a.core.cache.AddHotScore(ctx, int64(videos[20].ID), 2000, at); err != nil {
		t.Fatal(err)
	}
	if next := load(path); len(next.Items) != 1 || next.Items[0].ID != videos[20].ID {
		t.Fatalf("unstable live snapshot: %+v", next)
	}
	if n, err := a.redis.Del(ctx, key).Result(); err != nil || n != 1 {
		t.Fatalf("evict snapshot: %d %v", n, err)
	}
	expired := func(path string) {
		t.Helper()
		if body := get(path, 410).Body.String(); body != `{"error":"feed_cursor_expired"}` {
			t.Fatalf("unexpected error: %s", body)
		}
	}
	expired(path)
	if n, err := a.redis.Exists(ctx, key).Result(); err != nil || n != 0 {
		t.Fatal("continuation rebuilt the ranking")
	}
	fresh := load(home)
	keyFor(fresh.NextCursor)
	if len(fresh.Items) != 20 || fresh.Items[0].ID != videos[20].ID || fresh.NextCursor == first.NextCursor {
		t.Fatalf("refresh failed: %+v", fresh)
	}
	expired(path)
	expired("/api/v1/feed-items?scene=hot&cursor=" + first.NextCursor)
	if next := load(home + "&cursor=" + fresh.NextCursor); len(next.Items) != 1 || next.Items[0].ID != videos[19].ID {
		t.Fatalf("unexpected fresh continuation: %+v", next)
	}
}

// Pin the minute so a wall-clock tick cannot hide a same-minute replacement.
func TestConcurrentHotWindowCreation(t *testing.T) {
	a := integrationApp(t)
	at := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	key := fmt.Sprintf("feed:hot:window:v2:%d", at.Unix())
	t.Cleanup(func() { a.redis.Del(context.Background(), key, key+":id", "feed:hot:minute:v1:200101010000") })
	ctx := t.Context()
	for id, delta := range map[int64]int{1: 4, 2: 4, 3: -1} {
		if err := a.core.cache.AddHotScore(ctx, id, delta, at); err != nil {
			t.Fatal(err)
		}
	}
	first := domainfeed.HotCursor{WindowEnd: at}
	cache := a.core.cache
	ids := make(chan string, 8)
	for range cap(ids) {
		go func() {
			items, id, err := cache.ListHotWindowPage(ctx, first, 3)
			if err != nil || id == "" || len(items) != 2 || items[0].VideoID != 2 || items[1].VideoID != 1 {
				t.Errorf("bad initial ranking: %+v %q %v", items, id, err)
			}
			ids <- id
		}()
	}
	old := <-ids
	for i := 1; i < cap(ids); i++ {
		if id := <-ids; id != old {
			t.Errorf("concurrent readers got different snapshots: %q and %q", old, id)
		}
	}
	for _, k := range []string{key, key + ":id"} {
		if ttl, err := a.redis.TTL(ctx, k).Result(); err != nil || ttl <= 0 || ttl > 2*time.Minute {
			t.Fatalf("TTL %s: %v %v", k, ttl, err)
		}
	}
	if err := a.redis.Del(ctx, key+":id").Err(); err != nil {
		t.Fatal(err)
	}
	next := domainfeed.HotCursor{WindowEnd: at, Offset: 1, SnapshotID: old}
	if _, _, err := cache.ListHotWindowPage(ctx, next, 1); !errors.Is(err, domainfeed.ErrCursorExpired) {
		t.Fatalf("missing identity: %v", err)
	}
	if _, id, err := cache.ListHotWindowPage(ctx, first, 1); err != nil || id == old || id == "" {
		t.Fatalf("rebuild: %q %v", id, err)
	}
	if _, _, err := cache.ListHotWindowPage(ctx, next, 1); !errors.Is(err, domainfeed.ErrCursorExpired) {
		t.Fatalf("old offset accepted after rebuild: %v", err)
	}
}
