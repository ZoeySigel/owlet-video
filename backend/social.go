package main

import (
	"context"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	interaction "github.com/ZoeySigel/owlet-video/backend/internal/application/interaction"
	relation "github.com/ZoeySigel/owlet-video/backend/internal/application/relation"
	domainaccount "github.com/ZoeySigel/owlet-video/backend/internal/domain/account"
	domainrelation "github.com/ZoeySigel/owlet-video/backend/internal/domain/relation"
	interactionrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/interaction"
)

func paramID(c *gin.Context, key string) (uint, bool) {
	id, err := strconv.ParseUint(c.Param(key), 10, 63)
	if err != nil || id == 0 {
		errorJSON(c, 400, "invalid_id")
		return 0, false
	}
	return uint(id), true
}

func (a *App) action(change func(context.Context, int64, int64, string) (*interaction.ActionResult, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := paramID(c, "id")
		if !ok {
			return
		}
		out, err := change(c.Request.Context(), int64(currentID(c)), int64(id), c.GetHeader("Idempotency-Key"))
		if err != nil {
			coreError(c, err)
			return
		}
		a.invalidateVideo(id)
		c.JSON(200, gin.H{"liked": out.Active, "favorited": out.Active, "likesCount": out.LikeCount, "favoritesCount": out.FavoriteCount})
	}
}

func (a *App) activeActions(c *gin.Context, kind string) *gorm.DB {
	return a.db.WithContext(c.Request.Context()).Model(&interactionrepo.ActionModel{}).
		Where("user_id = ? AND action_type = ? AND status = 1", currentID(c), kind)
}

func (a *App) actionState(kind, field string) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := paramID(c, "id")
		if !ok {
			return
		}
		var n int64
		if err := a.activeActions(c, kind).Where("video_id=?", id).Count(&n).Error; err != nil {
			coreError(c, err)
			return
		}
		c.JSON(200, gin.H{field: n > 0})
	}
}

func (a *App) savedVideos(kind string, limit int) gin.HandlerFunc {
	return func(c *gin.Context) {
		items := []Video{}
		ids := a.activeActions(c, kind).Select("video_id")
		if err := a.db.WithContext(c.Request.Context()).Preload("User").Where("id IN (?)", ids).Order("id DESC").Limit(limit).Find(&items).Error; err != nil {
			coreError(c, err)
			return
		}
		for i := range items {
			a.hydrateVideo(&items[i])
		}
		c.JSON(200, items)
	}
}

func (a *App) comments(c *gin.Context) {
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	var list []Comment
	q := a.db.WithContext(c.Request.Context()).Preload("User").Where("video_id = ? AND EXISTS (SELECT 1 FROM video WHERE id=? AND status=2)", id, id).Order("id ASC").Limit(50)
	if cursor := c.Query("cursor"); cursor != "" {
		q = q.Where("id > ?", cursor)
	}
	if q.Find(&list).Error != nil {
		errorJSON(c, 500, "query_failed")
		return
	}
	c.JSON(200, list)
}

func (a *App) createComment(c *gin.Context) {
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	uid, key := int64(currentID(c)), c.GetHeader("Idempotency-Key")
	var body struct {
		Body string `json:"body"`
	}
	if c.ShouldBindJSON(&body) != nil {
		errorJSON(c, 400, "invalid_comment")
		return
	}
	out, err := a.core.interaction.CreateComment(ctx, uid, int64(id), body.Body, key)
	if err != nil {
		coreError(c, err)
		return
	}
	var result Comment
	if err := a.db.WithContext(ctx).Preload("User").
		Where("video_id = ? AND EXISTS (SELECT 1 FROM video WHERE id=? AND status=2)", id, id).
		First(&result, out.Comment.ID).Error; err != nil {
		coreError(c, err)
		return
	}
	a.invalidateVideo(id)
	if !out.Replayed {
		a.coreMentions(ctx, result)
	}
	c.JSON(201, struct {
		Comment
		CommentsCount int `json:"commentsCount"`
	}{result, out.CommentCount})
}

func (a *App) deleteComment(c *gin.Context) {
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	out, err := a.core.interaction.DeleteComment(c.Request.Context(), int64(id), int64(currentID(c)), "user")
	if err != nil {
		coreError(c, err)
		return
	}
	a.invalidateVideo(uint(out.VideoID))
	c.JSON(200, gin.H{"ok": true})
}

// Keep viewer-specific state out of the shared public profile and video caches.
func (a *App) followState(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	viewer := currentID(c)
	if id == viewer {
		coreError(c, domainrelation.ErrFollowSelfForbidden)
		return
	}
	var state struct {
		Following bool `json:"following"`
	}
	// Point lookup on (user_id, target_user_id), independent of the list limit.
	err := a.db.WithContext(c.Request.Context()).Table("account AS target").
		Select(`EXISTS (SELECT 1 FROM user_follow
            WHERE user_id = ? AND target_user_id = target.id AND status = ?) AS following`, viewer, domainrelation.FollowStatusActive).
		Where("target.id = ? AND target.status = ?", id, domainaccount.StatusNormal).
		Take(&state).Error
	if err != nil {
		coreError(c, err)
		return
	}
	c.JSON(200, state)
}

func (a *App) changeFollow(change func(context.Context, int64, int64, string) (*relation.FollowResult, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := paramID(c, "id")
		if !ok {
			return
		}
		out, err := change(c.Request.Context(), int64(currentID(c)), int64(id), c.GetHeader("Idempotency-Key"))
		if err != nil {
			coreError(c, err)
			return
		}
		c.JSON(200, gin.H{"following": out.Following, "followers": out.FollowerCount})
	}
}

func (a *App) relationList(c *gin.Context, followers bool) {
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	db := a.db.WithContext(c.Request.Context())
	q := db.Model(&Follow{}).Order("id DESC").Limit(100)
	if followers {
		q = q.Select("id, follower_id AS peer").Where("following_id = ?", id)
	} else {
		q = q.Select("id, following_id AS peer").Where("follower_id = ?", id)
	}
	list := []User{}
	if err := db.Table("users AS u").
		Select("u.id, u.username, u.avatar_url, u.bio, u.created_at").
		Joins("JOIN (?) AS f ON f.peer = u.id", q).Order("f.id DESC").Scan(&list).Error; err != nil {
		coreError(c, err)
		return
	}
	c.JSON(200, list)
}

func (a *App) followers(c *gin.Context) { a.relationList(c, true) }
func (a *App) following(c *gin.Context) { a.relationList(c, false) }
