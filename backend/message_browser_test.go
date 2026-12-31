package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
)

// Run with the exported frontend and a local Playwright install. All fixtures
// live in an isolated schema, including the session used by the browser.
func TestMessageHistoryBrowser(t *testing.T) {
	if os.Getenv("OWLET_MESSAGE_BROWSER") != "1" {
		t.Skip("opt-in browser test")
	}
	if _, err := os.Stat("../frontend/out/index.html"); err != nil {
		t.Fatal("run npm run build in frontend first")
	}
	a := messageHistoryApp(t)
	db := a.db
	me, token := uploadTestToken(t, a, "reader")
	peer, _ := uploadTestToken(t, a, "friend")
	other, _ := uploadTestToken(t, a, "neighbor")
	if err := db.Exec("INSERT INTO user_follow (user_id,target_user_id,status,created_at,updated_at) VALUES (?,?,1,NOW(),NOW())", me, peer).Error; err != nil {
		t.Fatal(err)
	}
	rows := []Message{{SenderID: other, RecipientID: me, Body: "separate thread"}}
	for i := range 101 {
		rows = append(rows, Message{SenderID: peer, RecipientID: me, Body: fmt.Sprintf("note %03d", i)})
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/api/", a.router())
	web := http.FileServer(http.Dir("../frontend/out"))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.SetCookie(w, &http.Cookie{Name: "owlet_access", Value: token, Path: "/api/v1", HttpOnly: true})
		}
		web.ServeHTTP(w, r)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	url := fmt.Sprintf("%s/?view=messages&peer=%d", server.URL, peer)
	cmd := exec.CommandContext(t.Context(), "node", "../frontend/scripts/test-message-history.mjs", url)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}
