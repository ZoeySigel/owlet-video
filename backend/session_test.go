package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestRefreshRotationAndViewerPrecondition(t *testing.T) {
	a := integrationApp(t)
	uid := fixtureVideos(t, a, 1)[0].UserID
	cookies, _ := sessionFixture(t, a, uid)
	router := a.router()
	request := func(method, path, viewer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"bio":"wrong viewer"}`))
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		req.Header.Set("X-Owlet-Viewer", viewer)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	if w := request("POST", "/api/v1/auth/logout", fmt.Sprint(uid+1)); w.Code != 409 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("wrong viewer logout: %d %s", w.Code, w.Body)
	}
	if w := request("PATCH", "/api/v1/me", fmt.Sprint(uid+1)); w.Code != 409 || !strings.Contains(w.Body.String(), "viewer_changed") {
		t.Fatalf("stale page wrote profile: %d %s", w.Code, w.Body.String())
	}
	if w := request("GET", "/api/v1/auth/me", fmt.Sprint(uid)); w.Code != 200 || strings.Contains(w.Body.String(), "wrong viewer") {
		t.Fatal(w.Body.String())
	}

	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- request("POST", "/api/v1/auth/refresh", "") }()
	}
	var updated []*http.Cookie
	for range 2 {
		response := <-responses
		switch response.Code {
		case 200:
			if updated != nil {
				t.Fatal("refresh reused")
			}
			updated = response.Result().Cookies()
		case 401:
			if len(response.Result().Cookies()) != 0 {
				t.Fatal("stale response cleared newer cookies")
			}
		default:
			t.Fatalf("refresh: %d %s", response.Code, response.Body.String())
		}
	}
	if len(updated) != 2 {
		t.Fatal("no successful rotation")
	}
	if w := callAPI(a, "POST", "/api/v1/auth/refresh", "", updated); w.Code != 200 {
		t.Fatal("winning session unusable")
	}
}

func TestRegistrationRollsBackWithSession(t *testing.T) {
	db := isolatedCoreDB(t)
	if err := initializeCoreDatabase(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, cfg: Config{JWTSecret: strings.Repeat("x", 32)}.defaults(), core: &coreServices{}}
	code := uuid.NewString()
	invite := Invite{CodeHash: shaHex(code), ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.db.Create(&invite).Error; err != nil {
		t.Fatal(err)
	}
	defer a.db.Delete(&invite)
	name := "new" + strings.ReplaceAll(uuid.NewString(), "-", "")
	// Reject session writes without changing unrelated database objects.
	if err := a.db.Exec("CREATE TRIGGER fail_sessions BEFORE INSERT ON sessions FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='injected session failure'").Error; err != nil {
		t.Fatal(err)
	}
	defer a.db.Exec("DROP TRIGGER fail_sessions")
	w := callAPI(a, "POST", "/api/v1/auth/register", fmt.Sprintf(`{"username":%q,"password":"sample-password","invite":%q}`, name, code), nil)
	if w.Code != 503 || len(w.Result().Cookies()) != 0 {
		t.Fatalf("session failure: %d %s", w.Code, w.Body.String())
	}
	if err := a.db.First(&invite, invite.ID).Error; err != nil || invite.UsedBy != nil {
		t.Fatal("invite consumed despite rollback", err)
	}
	var count int64
	if err := a.db.Model(&User{}).Where("username=?", name).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("partial registration", err)
	}
}
