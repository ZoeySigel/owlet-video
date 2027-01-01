package main

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	metrics "github.com/ZoeySigel/owlet-video/backend/internal/infra/metrics"
	exposurehttp "github.com/ZoeySigel/owlet-video/backend/internal/interfaces/http/exposure"
	feedhttp "github.com/ZoeySigel/owlet-video/backend/internal/interfaces/http/feed"
	messagehttp "github.com/ZoeySigel/owlet-video/backend/internal/interfaces/http/message"
	playbackhttp "github.com/ZoeySigel/owlet-video/backend/internal/interfaces/http/playback"
)

func errorJSON(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"error": code})
}

func currentID(c *gin.Context) uint { return c.MustGet("userID").(uint) }

func (a *App) router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), gin.Logger(), a.sameOrigin())
	r.Use(metrics.HTTPMiddleware())
	r.GET("/metrics", gin.WrapH(promhttp.Handler()))
	r.GET("/media/*key", a.serveMedia)
	r.HEAD("/media/*key", a.serveMedia)
	r.GET("/api/v1/capabilities", func(c *gin.Context) {
		if a.objects != nil && a.cfg.ObjectStorage.DirectUpload && a.cfg.ObjectStorage.PilotUserID != "" {
			a.authenticate(c, true)
			return
		}
		c.Next()
	}, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(200, gin.H{"engine": "gcfeed", "recommendation": true, "favorites": true, "baseline": coreBaseline, "directVideoUpload": a.directObjectUploadEnabled(c)})
	})
	a.adminRoutes(r)
	_ = r.SetTrustedProxies([]string{"127.0.0.1", "::1"})
	r.GET("/livez", func(c *gin.Context) { c.JSON(200, gin.H{"status": "ok"}) })
	r.GET("/healthz", a.health)
	v := r.Group("/api/v1")
	v.POST("/auth/register", a.rateLimit("register", 20, time.Hour), a.register)
	v.POST("/auth/login", a.rateLimit("login", 60, time.Hour), a.login)
	v.POST("/auth/refresh", a.refresh)
	v.POST("/auth/logout", a.logout)
	v.GET("/auth/me", a.auth(), a.me)
	v.GET("/users/:id", a.userProfile)
	v.GET("/users/:id/videos", a.userVideos)
	public := v.Group("", a.softAuth())
	public.GET("/videos", a.feed)
	v.GET("/videos/:id", a.videoDetail)
	v.GET("/videos/:id/comments", a.comments)
	public.GET("/tags/:tag/videos", a.tagFeed)
	v.GET("/users/:id/followers", a.followers)
	v.GET("/users/:id/following", a.following)
	auth := v.Group("")
	auth.Use(a.auth())
	a.objectUploadRoutes(auth)
	auth.PATCH("/me", a.updateMe)
	auth.PATCH("/auth/password", a.changePassword)
	auth.POST("/me/avatar", a.uploadAvatar)
	auth.POST("/covers", a.uploadCover)
	auth.POST("/uploads", a.initUpload)
	auth.GET("/uploads/:id", a.uploadStatus)
	auth.PUT("/uploads/:id/chunks/:index", a.uploadChunk)
	auth.POST("/uploads/:id/complete", a.completeUpload)
	auth.POST("/videos", a.publishVideo)
	auth.PUT("/videos/:id/like", a.rateLimit("like", 30, time.Minute), a.action(a.core.interaction.Like))
	auth.GET("/videos/:id/like", a.actionState("LIKE", "liked"))
	auth.DELETE("/videos/:id/like", a.rateLimit("like", 30, time.Minute), a.action(a.core.interaction.Unlike))
	auth.GET("/me/likes", a.savedVideos("LIKE", 30))
	auth.POST("/videos/:id/comments", a.rateLimit("comment", 10, time.Minute), a.createComment)
	auth.DELETE("/comments/:id", a.rateLimit("comment", 10, time.Minute), a.deleteComment)
	auth.GET("/users/:id/follow", a.followState)
	auth.PUT("/users/:id/follow", a.rateLimit("follow", 20, time.Minute), a.changeFollow(a.core.relation.Follow))
	auth.DELETE("/users/:id/follow", a.rateLimit("follow", 20, time.Minute), a.changeFollow(a.core.relation.Unfollow))
	auth.GET("/messages", a.conversations)
	auth.GET("/messages/:peer", a.thread)
	auth.GET("/messages/:peer/history", a.threadHistory)
	auth.POST("/messages/:peer", a.sendMessage)
	auth.GET("/notifications", a.notifications)
	auth.GET("/notifications/unread", a.unreadCount)
	auth.PATCH("/notifications/read", a.markNotificationsRead)
	auth.GET("/notifications/stream", a.notificationStream)
	fh := feedhttp.New(a.core.feed)
	public.GET("/feed-items", fh.ListFeedItems)
	public.POST("/feed-queries", fh.Query)

	eh := exposurehttp.New(a.core.exposure)
	auth.POST("/video-view-events", eh.CreateViewEvent)
	ph := playbackhttp.New(a.core.playback)
	auth.GET("/playback-config", ph.GetConfig)
	auth.GET("/preload-videos", ph.ListPreloadVideos)
	auth.POST("/playback-qos-reports", ph.CreateQoSReport)
	mh := messagehttp.New(a.core.message)
	auth.GET("/message-center", mh.List)
	auth.PATCH("/message-center", mh.MarkRead)
	auth.GET("/message-stats/unread", mh.CountUnread)
	auth.PUT("/videos/:id/favorite", a.action(a.core.interaction.Favorite))
	auth.DELETE("/videos/:id/favorite", a.action(a.core.interaction.Unfavorite))
	auth.GET("/videos/:id/favorite", a.actionState("FAVORITE", "favorited"))
	auth.GET("/me/favorites", a.savedVideos("FAVORITE", 100))
	auth.DELETE("/videos/:id", func(c *gin.Context) {
		id, ok := paramID(c, "id")
		if !ok {
			return
		}
		if err := a.core.video.Delete(c.Request.Context(), int64(currentID(c)), int64(id)); err != nil {
			coreError(c, err)
			return
		}
		a.invalidateVideo(id)
		c.JSON(200, gin.H{"ok": true})
	})
	return r
}
