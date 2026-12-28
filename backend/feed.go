package main

import (
	"strings"

	"github.com/gin-gonic/gin"

	feed "github.com/ZoeySigel/owlet-video/backend/internal/application/feed"
	domainfeed "github.com/ZoeySigel/owlet-video/backend/internal/domain/feed"
)

func (a *App) optionalUser(c *gin.Context) uint {
	if id, ok := c.Get("userID"); ok {
		return id.(uint)
	}
	return 0
}

func (a *App) tagFeed(c *gin.Context) {
	tag := strings.ToLower(c.Param("tag"))
	if len(tag) < 1 || len(tag) > 60 {
		errorJSON(c, 400, "invalid_tag")
		return
	}
	var videos []Video
	q := a.db.WithContext(c.Request.Context()).Preload("User").Where("id IN (?)", a.db.Model(&VideoTag{}).Select("video_id").Where("tag = ?", tag)).Order("id DESC").Limit(20)
	if cursor := c.Query("cursor"); cursor != "" {
		q = q.Where("id < ?", cursor)
	}
	if q.Find(&videos).Error != nil {
		errorJSON(c, 500, "feed_failed")
		return
	}
	for i := range videos {
		a.hydrateVideo(&videos[i])
	}
	c.JSON(200, videos)
}

func (a *App) feed(c *gin.Context) {
	sort := c.DefaultQuery("sort", "latest")
	switch sort {
	case "latest", "timeline", "hot", "following", "recommend":
	default:
		errorJSON(c, 400, "invalid_sort")
		return
	}
	scene := domainfeed.Scene(sort)
	if sort == "latest" {
		scene = domainfeed.SceneTimeline
	}
	if (sort == "recommend" || sort == "following") && a.optionalUser(c) == 0 {
		errorJSON(c, 401, "login_required")
		return
	}
	result, err := a.core.feed.GetFeed(c.Request.Context(), feed.FeedRequest{Scene: scene, ViewerID: int64(a.optionalUser(c)), Cursor: c.Query("cursor"), Limit: 20, ClientContext: map[string]string{"request_id": c.GetHeader("X-Request-ID")}})
	if err != nil {
		coreError(c, err)
		return
	}
	items := make([]Video, 0, len(result.Items))
	for _, v := range result.Items {
		items = append(items, Video{ID: uint(v.VideoID), UserID: uint(v.AuthorID), User: User{ID: uint(v.AuthorID), Username: v.AuthorNickname, AvatarURL: v.AuthorAvatarURL}, Title: v.Title, Description: v.Description, PlayURL: v.MediaURL, CoverURL: v.CoverURL, LikesCount: int64(v.LikeCount), CommentsCount: int64(v.CommentCount), FavoritesCount: int64(v.FavoriteCount), PublishedAt: v.PublishedAt})
	}
	next := result.NextCursor
	if !result.HasMore {
		next = ""
	}
	c.JSON(200, gin.H{"items": items, "nextCursor": next})
}
