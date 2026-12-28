package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9_]{3,40}$`)

type tokenClaims struct {
	Kind      string `json:"kind"`
	SessionID string `json:"sid"`
	jwt.RegisteredClaims
}

func (a *App) signToken(userID uint, sessionID, kind string, ttl time.Duration) (string, error) {
	claims := tokenClaims{Kind: kind, SessionID: sessionID, RegisteredClaims: jwt.RegisteredClaims{Subject: strconv.FormatUint(uint64(userID), 10), IssuedAt: jwt.NewNumericDate(time.Now()), ExpiresAt: jwt.NewNumericDate(time.Now().Add(ttl)), ID: uuid.NewString()}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(a.cfg.JWTSecret))
}

func (a *App) parseToken(raw, kind string) (*tokenClaims, error) {
	claims := &tokenClaims{}
	parsed, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
			return nil, errors.New("unexpected signing method")
		}
		return []byte(a.cfg.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid || claims.Kind != kind {
		return nil, errors.New("invalid token")
	}
	return claims, nil
}

func (a *App) setCookies(c *gin.Context, access, refresh string) {
	set := func(name, value, path string, maxAge int) {
		http.SetCookie(c.Writer, &http.Cookie{Name: name, Value: value, Path: path, MaxAge: maxAge, HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
	}
	set("owlet_access", access, "/api/v1", int(accessTTL.Seconds()))
	set("owlet_refresh", refresh, "/api/v1/auth", int(refreshTTL.Seconds()))
}

func (a *App) clearCookies(c *gin.Context) {
	for _, name := range []string{"owlet_access", "owlet_refresh"} {
		path := "/api/v1"
		if name == "owlet_refresh" {
			path = "/api/v1/auth"
		}
		http.SetCookie(c.Writer, &http.Cookie{Name: name, Path: path, MaxAge: -1, HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode})
	}
}

type sessionTokens struct{ access, refresh string }

func (a *App) issueTokens(uid uint, sid string) (sessionTokens, error) {
	var t sessionTokens
	var err error
	t.access, err = a.signToken(uid, sid, "access", accessTTL)
	if err != nil {
		return t, err
	}
	t.refresh, err = a.signToken(uid, sid, "refresh", refreshTTL)
	return t, err
}

// Never send Set-Cookie from inside a transaction. Its commit can still fail.
func (a *App) createSession(tx *gorm.DB, uid uint) (sessionTokens, error) {
	sid := uuid.NewString()
	t, err := a.issueTokens(uid, sid)
	if err != nil {
		return t, err
	}
	return t, tx.Create(&Session{ID: sid, UserID: uid, RefreshHash: shaHex(t.refresh), ExpiresAt: time.Now().Add(refreshTTL)}).Error
}

func (a *App) auth() gin.HandlerFunc { return func(c *gin.Context) { a.authenticate(c, false) } }

func (a *App) sameOrigin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead && c.Request.Method != http.MethodOptions {
			if raw := c.GetHeader("Origin"); raw != "" {
				u, err := url.Parse(raw)
				if err != nil || !strings.EqualFold(u.Host, c.Request.Host) {
					errorJSON(c, 403, "origin_mismatch")
					return
				}
			}
		}
		c.Next()
	}
}

var limitScript = redis.NewScript(`local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('PEXPIRE',KEYS[1],ARGV[1]) end; return n`)

func (a *App) rateLimit(key string, max int64, window time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		subject := c.ClientIP()
		if uid, ok := c.Get("userID"); ok {
			subject = "user:" + strconv.FormatUint(uint64(uid.(uint)), 10)
		}
		limitKey := "limit:" + key + ":" + subject
		// Track the same budget locally even while Redis is healthy. Falling back
		// therefore never starts a fresh local allowance in the middle of an outage.
		allowed, localErr := a.state().limiter.take(limitKey, max, window, time.Now())
		if localErr != nil {
			errorJSON(c, 503, "rate_limit_unavailable")
			return
		}
		if !allowed {
			errorJSON(c, 429, "rate_limited")
			return
		}
		var result int64
		err := a.withRedis(c.Request.Context(), func(ctx context.Context) error {
			var e error
			result, e = limitScript.Run(ctx, a.redis, []string{limitKey}, window.Milliseconds()).Int64()
			return e
		})
		if err == nil && result > max {
			errorJSON(c, 429, "rate_limited")
			return
		}
		c.Next()
	}
}

func (a *App) register(c *gin.Context) {
	var body struct{ Username, Password, Invite string }
	if c.ShouldBindJSON(&body) != nil || !usernamePattern.MatchString(body.Username) || len(body.Password) < 12 || len(body.Password) > 72 || len(body.Invite) < 20 {
		errorJSON(c, 400, "invalid_registration")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
	if err != nil {
		errorJSON(c, 500, "password_error")
		return
	}
	var user User
	var tokens sessionTokens
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var invite Invite
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("code_hash = ? AND used_by IS NULL AND expires_at > ?", shaHex(body.Invite), time.Now()).First(&invite).Error; err != nil {
			return err
		}
		user = User{Username: body.Username, PasswordHash: string(hash)}
		if err := a.createCoreUser(tx, &user); err != nil {
			return err
		}
		if err := tx.Model(&invite).Update("used_by", user.ID).Error; err != nil {
			return err
		}
		var err error
		tokens, err = a.createSession(tx, user.ID)
		return err
	})
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, gorm.ErrDuplicatedKey) {
			authError(c, err)
			return
		}
		errorJSON(c, 400, "invalid_invite_or_username")
		return
	}
	a.setCookies(c, tokens.access, tokens.refresh)
	c.JSON(201, user)
}

func (a *App) login(c *gin.Context) {
	var body struct{ Username, Password string }
	if c.ShouldBindJSON(&body) != nil {
		errorJSON(c, 400, "invalid_request")
		return
	}
	var user User
	err := a.db.WithContext(c.Request.Context()).Where("username = ?", body.Username).First(&user).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		authError(c, err)
		return
	}
	if err != nil || len(body.Password) > 72 || bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(body.Password)) != nil {
		errorJSON(c, 401, "invalid_credentials")
		return
	}
	// Serialize session creation with administrative password resets and bans.
	// A login that verified an old password cannot escape a concurrent reset.
	var tokens sessionTokens
	changed := errors.New("credentials_changed")
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var account struct {
			Account  string
			Password string
			Status   int
		}
		if err := tx.Table("account").Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", user.ID).Take(&account).Error; err != nil {
			return err
		}
		if account.Status != 1 {
			return errDisabledAccount
		}
		if account.Account != user.Username || account.Password != user.PasswordHash {
			return changed
		}
		var err error
		tokens, err = a.createSession(tx, user.ID)
		return err
	})
	if err != nil {
		if errors.Is(err, errDisabledAccount) {
			errorJSON(c, 403, "account_disabled")
		} else if errors.Is(err, changed) {
			errorJSON(c, 401, "invalid_credentials")
		} else {
			errorJSON(c, 503, "auth_unavailable")
		}
		return
	}
	a.setCookies(c, tokens.access, tokens.refresh)
	c.JSON(200, user)
}

func (a *App) refresh(c *gin.Context) {
	raw, err := c.Cookie("owlet_refresh")
	if err != nil {
		errorJSON(c, 401, "invalid_session")
		return
	}
	claims, err := a.parseToken(raw, "refresh")
	if err != nil {
		errorJSON(c, 401, "invalid_session")
		return
	}
	uid, err := strconv.ParseUint(claims.Subject, 10, 64)
	if err != nil {
		errorJSON(c, 401, "invalid_session")
		return
	}
	tokens, err := a.issueTokens(uint(uid), claims.SessionID)
	if err != nil {
		errorJSON(c, 500, "session_error")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.DBTimeout)
	defer cancel()
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockActiveSession(tx, uint(uid), claims.SessionID)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(session.RefreshHash), []byte(shaHex(raw))) != 1 {
			return errInvalidSession
		}
		return tx.Model(&session).Updates(map[string]any{"refresh_hash": shaHex(tokens.refresh), "expires_at": time.Now().Add(refreshTTL)}).Error
	})
	if err != nil {
		// A stale parallel refresh must not clear the winning response's cookies.
		authError(c, err)
		return
	}
	a.setCookies(c, tokens.access, tokens.refresh)
	c.JSON(200, gin.H{"ok": true})
}

func (a *App) logout(c *gin.Context) {
	sid, subject := "", ""
	if raw, err := c.Cookie("owlet_refresh"); err == nil {
		if claims, e := a.parseToken(raw, "refresh"); e == nil {
			sid, subject = claims.SessionID, claims.Subject
		}
	}
	if sid == "" {
		if raw, present := accessCredential(c); present {
			if claims, e := a.parseToken(raw, "access"); e == nil {
				sid, subject = claims.SessionID, claims.Subject
			}
		}
	}
	if expected := c.GetHeader("X-Owlet-Viewer"); expected != "" && subject != "" && expected != subject {
		errorJSON(c, 409, "viewer_changed")
		return
	}
	if sid != "" {
		now := time.Now()
		if a.db.WithContext(c.Request.Context()).Model(&Session{}).Where("id = ?", sid).Update("revoked_at", now).Error != nil {
			errorJSON(c, 503, "logout_failed")
			return
		}
	}
	a.clearCookies(c)
	c.JSON(200, gin.H{"ok": true})
}

func (a *App) me(c *gin.Context) {
	var u User
	if a.db.First(&u, currentID(c)).Error != nil {
		errorJSON(c, 404, "user_not_found")
		return
	}
	c.JSON(200, struct {
		User
		IsAdmin bool `json:"isAdmin"`
	}{u, c.GetString("userRole") == "admin"})
}

func (a *App) updateMe(c *gin.Context) {
	var body struct {
		Bio      *string `json:"bio"`
		Username *string `json:"username"`
	}
	if c.ShouldBindJSON(&body) != nil {
		errorJSON(c, 400, "invalid_profile")
		return
	}
	updates := map[string]any{}
	if body.Bio != nil {
		if len(*body.Bio) > 500 {
			errorJSON(c, 400, "invalid_profile")
			return
		}
		updates["bio"] = *body.Bio
	}
	if body.Username != nil {
		if !usernamePattern.MatchString(*body.Username) {
			errorJSON(c, 400, "invalid_username")
			return
		}
		updates["account"], updates["nickname"] = *body.Username, *body.Username
	}
	if len(updates) == 0 {
		errorJSON(c, 400, "empty_update")
		return
	}
	var tokens sessionTokens
	uid := currentID(c)
	err := a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if _, err := lockActiveSession(tx, uid, c.GetString("sessionID")); err != nil {
			return err
		}
		if err := tx.Table("account").Where("id=?", uid).Updates(updates).Error; err != nil {
			return err
		}
		if body.Username == nil {
			return nil
		}
		if err := revokeSessions(tx, uid); err != nil {
			return err
		}
		var err error
		tokens, err = a.createSession(tx, uid)
		return err
	})
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		errorJSON(c, 409, "update_failed")
		return
	}
	if err != nil {
		authError(c, err)
		return
	}
	if body.Username != nil {
		a.setCookies(c, tokens.access, tokens.refresh)
	}
	a.invalidateAuthor(uid)
	a.me(c)
}

func (a *App) changePassword(c *gin.Context) {
	var body struct {
		OldPassword string `json:"oldPassword"`
		NewPassword string `json:"newPassword"`
	}
	if c.ShouldBindJSON(&body) != nil || len(body.NewPassword) < 12 || len(body.NewPassword) > 72 {
		errorJSON(c, 400, "invalid_password")
		return
	}
	var u User
	if a.db.First(&u, currentID(c)).Error != nil || bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(body.OldPassword)) != nil {
		errorJSON(c, 401, "invalid_credentials")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(body.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		errorJSON(c, 500, "password_error")
		return
	}
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if _, err := lockActiveSession(tx, u.ID, c.GetString("sessionID")); err != nil {
			return err
		}
		result := tx.Table("account").Where("id=? AND BINARY password=?", u.ID, u.PasswordHash).Update("password", string(hash))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errInvalidSession
		}
		return revokeSessions(tx, u.ID)
	})
	if err != nil {
		authError(c, err)
		return
	}
	a.clearCookies(c)
	c.JSON(200, gin.H{"ok": true})
}

func (a *App) userProfile(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		errorJSON(c, 400, "invalid_id")
		return
	}
	var u User
	if a.db.First(&u, id).Error != nil {
		errorJSON(c, 404, "user_not_found")
		return
	}
	var videos, followers, following, likes int64
	a.db.Model(&Video{}).Where("user_id = ?", id).Count(&videos)
	a.db.Model(&Follow{}).Where("following_id = ?", id).Count(&followers)
	a.db.Model(&Follow{}).Where("follower_id = ?", id).Count(&following)
	a.db.Model(&Like{}).Joins("JOIN videos ON videos.id = likes.video_id").Where("videos.user_id = ?", id).Count(&likes)
	c.JSON(200, gin.H{"user": u, "videos": videos, "followers": followers, "following": following, "likes": likes})
}
