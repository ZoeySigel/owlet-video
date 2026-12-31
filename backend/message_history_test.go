package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func messageHistoryApp(t *testing.T) *App {
	t.Helper()
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	if !db.Migrator().HasIndex(&Message{}, "idx_messages_thread") {
		t.Fatal("missing thread index")
	}
	a := &App{db: db, cfg: Config{JWTSecret: strings.Repeat("x", 32)}.defaults()}
	if err := a.initCore(); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestMessageHistory(t *testing.T) {
	a := messageHistoryApp(t)
	db := a.db
	me, token := uploadTestToken(t, a, "reader")
	peer, _ := uploadTestToken(t, a, "friend")
	other, otherToken := uploadTestToken(t, a, "outsider")
	cookies := []*http.Cookie{{Name: "owlet_access", Value: token}}
	path := fmt.Sprintf("/api/v1/messages/%d", peer)
	history := path + "/history"
	if w := callAPI(a, "GET", history, "", nil); w.Code != 401 {
		t.Fatalf("anonymous read: %d", w.Code)
	}
	for _, query := range []string{"before=", "before=%ZZ", "before=-1", "before=0", "before=3.5", "before=1&before=2", "before=18446744073709551616"} {
		if w := callAPI(a, "GET", history+"?"+query, "", cookies); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_cursor") {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
	}

	type page struct {
		Items      []Message
		NextCursor string
	}
	read := func(before string) page {
		t.Helper()
		url := history
		if before != "" {
			url += "?before=" + before
		}
		w := callAPI(a, "GET", url, "", cookies)
		var p page
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" || json.Unmarshal(w.Body.Bytes(), &p) != nil || p.Items == nil {
			t.Fatalf("history: %d %s", w.Code, w.Body)
		}
		return p
	}
	if p := read(""); len(p.Items) != 0 || p.NextCursor != "" {
		t.Fatal("expected empty page")
	}

	// Tie all timestamps, interleave unrelated conversations and cross the
	// JavaScript safe-integer boundary. Only the server cursor is exact.
	now := time.Now().UTC().Truncate(time.Second)
	var rows, want []Message
	for i := range 101 {
		id := uint(1<<53 + 3*i + 1)
		m := Message{ID: id, SenderID: me, RecipientID: peer, Body: fmt.Sprint(i), CreatedAt: now}
		if i%2 == 1 {
			m.SenderID, m.RecipientID = peer, me
		}
		want = append(want, m)
		rows = append(rows, m,
			Message{ID: id + 1, SenderID: other, RecipientID: peer, Body: "secret", CreatedAt: now},
			Message{ID: id + 2, SenderID: me, RecipientID: other, Body: "different", CreatedAt: now},
		)
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	check := func(p page, expected []Message, more bool) {
		t.Helper()
		next := ""
		if more {
			next = strconv.FormatUint(uint64(expected[0].ID), 10)
		}
		if !slices.EqualFunc(p.Items, expected, func(a, b Message) bool {
			return a.ID == b.ID && a.Body == b.Body && a.SenderID == b.SenderID && a.RecipientID == b.RecipientID
		}) || p.NextCursor != next {
			t.Fatalf("unexpected page: count=%d next=%q, want %d and %q", len(p.Items), p.NextCursor, len(expected), next)
		}
	}
	first := read("")
	check(first, want[51:], true)
	w := callAPI(a, "GET", path, "", cookies)
	var legacy []Message
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &legacy) != nil {
		t.Fatal("legacy thread must remain an array")
	}
	check(page{Items: legacy}, want[51:], false)

	// A new arrival and removal of the cursor row must not move the boundary.
	if err := db.Create(&Message{SenderID: peer, RecipientID: me, Body: "new"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&Message{}, want[51].ID).Error; err != nil {
		t.Fatal(err)
	}
	second := read(first.NextCursor)
	check(second, want[1:51], true)
	check(read(second.NextCursor), want[:1], false)
	check(read(strconv.FormatUint(uint64(want[50].ID), 10)), want[:50], false)

	// Existing verified databases have no composite index until an operator adds it.
	if err := db.Migrator().DropIndex(&Message{}, "idx_messages_thread"); err != nil {
		t.Fatal(err)
	}
	check(read(first.NextCursor), want[1:51], true)

	// Reusing another user's numeric boundary never grants access to their thread.
	cookies[0].Value = otherToken
	p := read(first.NextCursor)
	if len(p.Items) != 50 {
		t.Fatalf("other viewer: %d items", len(p.Items))
	}
	for _, m := range p.Items {
		if m.SenderID != other || m.RecipientID != peer || m.Body != "secret" {
			t.Fatal("cross-thread disclosure")
		}
	}
}
