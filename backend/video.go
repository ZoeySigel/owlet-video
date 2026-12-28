package main

import "github.com/gin-gonic/gin"

func (a *App) hydrateVideo(v *Video) {
	v.PlayURL = mediaURL(v.FilePath)
	v.CoverURL = mediaURL(v.CoverPath)
}

func (a *App) videoDetail(c *gin.Context) {
	id, ok := paramID(c, "id")
	if !ok {
		return
	}
	// Moderation must also hide an already cached detail on every API process.
	var visible int64
	if err := a.db.WithContext(c.Request.Context()).Table("video").Where("id=? AND status=2", id).Count(&visible).Error; err != nil {
		errorJSON(c, 503, "video_temporarily_unavailable")
		return
	}
	if visible == 0 {
		errorJSON(c, 404, "video_not_found")
		return
	}
	result, err := a.detail(c.Request.Context(), id)
	if err != nil {
		c.Header("Retry-After", "1")
		errorJSON(c, 503, "video_temporarily_unavailable")
		return
	}
	if result.value.Missing {
		errorJSON(c, 404, "video_not_found")
		return
	}
	if result.stale {
		c.Header("X-Cache", "stale")
	} else {
		c.Header("X-Cache", "fresh")
	}
	c.JSON(200, result.value.Video)
}

func (a *App) userVideos(c *gin.Context) {
	var videos []Video
	q := a.db.Preload("User").Where("user_id = ?", c.Param("id")).Order("id DESC").Limit(30)
	if cursor := c.Query("cursor"); cursor != "" {
		q = q.Where("id < ?", cursor)
	}
	if q.Find(&videos).Error != nil {
		errorJSON(c, 500, "query_failed")
		return
	}
	for i := range videos {
		a.hydrateVideo(&videos[i])
	}
	c.JSON(200, videos)
}
