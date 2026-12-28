package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	middleware "github.com/ZoeySigel/owlet-video/backend/internal/interfaces/http/middleware"
)

// Every request already needs the current account role and status. Resolve
// the access grant with a single indexed join, including revocation and expiry.
// No second authority to invalidate, even during a Redis outage.
func (a *App) sessionAccess(parent context.Context, uid uint, sid string) (accountAccess, error) {
	ctx, cancel := context.WithTimeout(parent, a.state().cfg.DBTimeout)
	defer cancel()
	var account accountAccess
	err := a.db.WithContext(ctx).Table("sessions AS s").
		Select("a.role, a.status").Joins("JOIN account AS a ON a.id = s.user_id").
		Where("s.id = ? AND s.user_id = ? AND s.revoked_at IS NULL AND s.expires_at > ?", sid, uid, time.Now()).Take(&account).Error
	return account, err
}

type accountAccess struct {
	Role   string
	Status int
}

func revokeSessions(tx *gorm.DB, uid uint) error {
	return tx.Model(&Session{}).Where("user_id = ? AND revoked_at IS NULL", uid).Update("revoked_at", time.Now()).Error
}

var errInvalidSession = errors.New("invalid_session")
var errDisabledAccount = errors.New("account_disabled")

// Lock the account first, like administrative changes, and recheck the
// requesting session under that lock before issuing replacement credentials.
func lockActiveSession(tx *gorm.DB, uid uint, sid string) (Session, error) {
	var account accountAccess
	var session Session
	lock := clause.Locking{Strength: "UPDATE"}
	if err := tx.Table("account").Select("status").Clauses(lock).Where("id=?", uid).Take(&account).Error; err != nil {
		return session, err
	}
	if account.Status != 1 {
		return session, errDisabledAccount
	}
	err := tx.Clauses(lock).Where("id=? AND user_id=? AND revoked_at IS NULL AND expires_at > ?", sid, uid, time.Now()).Take(&session).Error
	return session, err
}

func authError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errInvalidSession), errors.Is(err, gorm.ErrRecordNotFound):
		errorJSON(c, 401, "invalid_session")
	case errors.Is(err, errDisabledAccount):
		errorJSON(c, 403, "account_disabled")
	default:
		c.Header("Retry-After", "1")
		errorJSON(c, 503, "auth_unavailable")
	}
}

func accessCredential(c *gin.Context) (string, bool) {
	if header := c.GetHeader("Authorization"); header != "" {
		parts := strings.Fields(header)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return parts[1], true
		}
		return "", true
	}
	raw, err := c.Cookie("owlet_access")
	return raw, err != http.ErrNoCookie
}

func (a *App) authenticate(c *gin.Context, optional bool) {
	raw, present := accessCredential(c)
	if !present && optional {
		c.Next()
		return
	}
	if !present {
		errorJSON(c, 401, "login_required")
		return
	}
	claims, err := a.parseToken(raw, "access")
	if err != nil {
		errorJSON(c, 401, "invalid_session")
		return
	}
	uid, err := strconv.ParseUint(claims.Subject, 10, 64)
	if err != nil || uid == 0 {
		errorJSON(c, 401, "invalid_session")
		return
	}
	account, err := a.sessionAccess(c.Request.Context(), uint(uid), claims.SessionID)
	if err != nil {
		authError(c, err)
		return
	}
	if account.Status != 1 {
		authError(c, errDisabledAccount)
		return
	}
	// A second browser tab can change the cookie after this page renders.
	// The optional header is only a precondition, never a source of identity.
	if expected := c.GetHeader("X-Owlet-Viewer"); expected != "" && expected != claims.Subject {
		errorJSON(c, 409, "viewer_changed")
		return
	}
	c.Set("userID", uint(uid))
	c.Set("userRole", account.Role)
	c.Set(middleware.ContextUserIDKey, int64(uid))
	c.Set(middleware.ContextRoleKey, account.Role)
	c.Set("sessionID", claims.SessionID)
	c.Next()
}

func (a *App) softAuth() gin.HandlerFunc { return func(c *gin.Context) { a.authenticate(c, true) } }
