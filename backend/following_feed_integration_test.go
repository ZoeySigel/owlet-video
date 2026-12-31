package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	domainfeed "github.com/ZoeySigel/owlet-video/backend/internal/domain/feed"
	cache "github.com/ZoeySigel/owlet-video/backend/internal/infra/cache"
	account "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/account"
	feedrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/feed"
	video "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/video"
	"github.com/redis/go-redis/v9"
)

func followingRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR not configured")
	}
	r := testRedis(addr)
	t.Cleanup(func() { r.Close() })
	return r
}

// Check the actual Redis selection before any SQL fallback can mask ordering bugs.
func TestFollowingIndexBoundaries(t *testing.T) {
	r := followingRedis(t)
	c := cache.NewFeedCache(r)
	ctx := t.Context()
	viewer := time.Now().UnixNano()
	author := viewer + 1
	for _, version := range []string{"v1", "v2"} {
		inbox := fmt.Sprintf("feed:following:inbox:%s:%d", version, viewer)
		outbox := fmt.Sprintf("feed:following:author:%s:%d", version, author)
		t.Cleanup(func() { r.Del(context.Background(), inbox, outbox) })
	}
	// Old workers may still be writing the score-based format during rollout.
	legacy := fmt.Sprintf("feed:following:inbox:v1:%d", viewer)
	if err := r.ZAdd(ctx, legacy, redis.Z{Score: 1, Member: "42:7:2027-01-01T00:00:00Z"}).Err(); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("offset", 8*3600))
	items := []*domainfeed.FeedPageItem{
		{VideoID: 1, PublishedAt: at.Add(time.Nanosecond)},
		{VideoID: math.MaxInt64, PublishedAt: at},
		{VideoID: 2000001, PublishedAt: at},
		{VideoID: 1000001, PublishedAt: at},
		{VideoID: 999999, PublishedAt: at},
		{VideoID: 2, PublishedAt: at.Add(-time.Nanosecond)},
	}
	if err := c.BackfillInbox(ctx, author, viewer, items[1:], 10); err != nil {
		t.Fatal(err)
	}
	if err := c.AddInboxItems(ctx, author, []int64{viewer}, items[0], 10); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if err := c.AddAuthorOutboxItem(ctx, author, item, 10); err != nil {
			t.Fatal(err)
		}
	}
	for _, source := range []struct {
		name    string
		user    int64
		authors []int64
	}{
		{"inbox", viewer, nil},
		{"author", viewer + 2, []int64{author}},
		{"merged", viewer, []int64{author}},
	} {
		t.Run(source.name, func(t *testing.T) {
			var cursor *domainfeed.TimelineCursor
			for i, item := range items {
				got, ok, err := c.ListFollowingIndexPage(ctx, source.user, source.authors, cursor, 1)
				if err != nil || !ok || len(got) != 1 {
					t.Fatalf("position %d: missing %d: %v", i, item.VideoID, err)
				}
				if got[0].VideoID != item.VideoID || !got[0].PublishedAt.Equal(item.PublishedAt) || got[0].AuthorID != author {
					t.Fatalf("position %d: got %d at %v, want %d at %v", i, got[0].VideoID, got[0].PublishedAt, item.VideoID, item.PublishedAt)
				}
				cursor = &domainfeed.TimelineCursor{VideoID: item.VideoID, PublishedAt: item.PublishedAt}
			}
			if got, ok, err := c.ListFollowingIndexPage(ctx, source.user, source.authors, cursor, 1); err != nil || ok || len(got) != 0 {
				t.Fatal("unexpected extra page", err)
			}
		})
	}
	if n, err := r.ZCard(ctx, legacy).Result(); err != nil || n != 1 {
		t.Fatal("legacy key changed", n, err)
	}
	if got, _, err := c.ListFollowingIndexPage(ctx, viewer, []int64{author}, nil, 10); err != nil || len(got) != len(items) {
		t.Fatal("overlapping indexes must be deduplicated", len(got), err)
	}
	if err := c.BackfillInbox(ctx, author, viewer, items, 3); err != nil {
		t.Fatal(err)
	}
	got, _, err := c.ListFollowingIndexPage(ctx, viewer, nil, nil, 10)
	if err != nil || len(got) != 3 || got[0].VideoID != 1 || got[1].VideoID != math.MaxInt64 || got[2].VideoID != 2000001 {
		t.Errorf("rank trimming kept the wrong three items: %v", err)
	}
}

func TestFollowingFeedCacheAndSQL(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, redis: followingRedis(t), cfg: Config{JWTSecret: strings.Repeat("x", 32)}.defaults()}
	if err := a.initCore(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// Explicit IDs in a private schema allow a real page boundary at a million.
	base := time.Now().Unix() * 1_000_000
	viewer, author := base+100, base+101
	users := []account.UserModel{{ID: viewer, Account: "reader", Role: "user"}, {ID: author, Account: "writer", Role: "user"}}
	if err := db.Create(&users).Error; err != nil {
		t.Fatal(err)
	}
	cookies, _ := sessionFixture(t, a, uint(viewer))
	inbox := fmt.Sprintf("feed:following:inbox:v2:%d", viewer)
	old := fmt.Sprintf("feed:following:inbox:v1:%d", viewer)
	keys := []string{inbox, old}
	t.Cleanup(func() { a.redis.Del(context.Background(), keys...) })
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	var rows []video.VideoModel
	var items []*domainfeed.FeedPageItem
	for i := range 63 {
		// Newer timestamps can have smaller IDs. Rows 20 and 21 tie on time.
		id := base + int64(i) + 1
		published := at.Add(time.Duration(900-i) * time.Millisecond)
		if i == 19 || i == 20 {
			id = base + 1_000_000 + int64(19-i)
			published = at.Add(880 * time.Millisecond)
		}
		rows = append(rows, video.VideoModel{ID: id, AuthorID: author, Title: fmt.Sprintf("following-%02d", i), PublishedAt: &published})
		items = append(items, &domainfeed.FeedPageItem{VideoID: id, AuthorID: author, PublishedAt: published})
		keys = append(keys, fmt.Sprintf("video:card:v1:%d", id), fmt.Sprintf("video:stat:v2:%d", id))
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if w := callAPI(a, "PUT", fmt.Sprintf("/api/v1/users/%d/follow", author), "", cookies); w.Code != 200 {
		t.Fatalf("follow: %d %s", w.Code, w.Body)
	}
	page := func(t *testing.T, cursor string, start int) string {
		t.Helper()
		w := callAPI(a, "GET", "/api/v1/videos?sort=following&cursor="+cursor, "", cookies)
		var p struct {
			Items      []Video
			NextCursor string
		}
		end := min(start+20, len(items))
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || len(p.Items) != end-start || (p.NextCursor != "") != (end < len(items)) {
			t.Fatalf("page at %d: HTTP %d, %d items", start, w.Code, len(p.Items))
		}
		for i, v := range p.Items {
			want := items[start+i]
			if int64(v.ID) != want.VideoID || !v.PublishedAt.Equal(want.PublishedAt) {
				t.Fatalf("position %d: got %d at %v, want %d at %v", start+i, v.ID, v.PublishedAt, want.VideoID, want.PublishedAt)
			}
		}
		return p.NextCursor
	}
	clear := func() {
		t.Helper()
		if err := a.redis.Del(ctx, inbox, old).Err(); err != nil {
			t.Fatal(err)
		}
	}
	warm := func(batch []*domainfeed.FeedPageItem) {
		t.Helper()
		if err := a.core.cache.BackfillInbox(ctx, author, viewer, batch, 100); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("warm", func(t *testing.T) {
		// A silent fallback on every request would hide a broken cache.
		repo := feedrepo.New(db)
		edge := &domainfeed.TimelineCursor{PublishedAt: items[19].PublishedAt, VideoID: items[19].VideoID}
		candidates, ok, err := a.core.cache.ListFollowingIndexPage(ctx, viewer, nil, edge, 21)
		if err != nil || !ok || len(candidates) != 21 {
			t.Fatal("missing warm continuation", err)
		}
		if valid, err := repo.MatchesFollowingPage(ctx, viewer, edge, candidates); err != nil || !valid {
			t.Fatal("valid continuation rejected", err)
		}
		candidates[0].PublishedAt = candidates[0].PublishedAt.Add(-time.Millisecond)
		if valid, err := repo.MatchesFollowingPage(ctx, viewer, edge, candidates); err != nil || valid {
			t.Fatal("timestamp mismatch accepted", err)
		}
		cursor := ""
		for i := 0; i < len(items); i += 20 {
			cursor = page(t, cursor, i)
		}
	})
	t.Run("switch sources", func(t *testing.T) {
		clear()
		cursor := page(t, "", 0)
		warm(items)
		cursor = page(t, cursor, 20)
		clear()
		cursor = page(t, cursor, 40)
		warm(items)
		page(t, cursor, 60)
	})
	t.Run("gap at continuation", func(t *testing.T) {
		clear()
		cursor := page(t, "", 0)
		warm(items[21:])
		page(t, cursor, 20)
	})
	t.Run("full but missing newest", func(t *testing.T) {
		clear()
		warm(items[1:])
		page(t, "", 0)
	})
}
