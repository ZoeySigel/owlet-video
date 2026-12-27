package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm/clause"

	messagerepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/message"
)

func (a *App) conversations(c *gin.Context) {
	uid := currentID(c)
	// Preserve the previous 500-message window and order by most recent contact.
	peers := []User{}
	err := a.db.WithContext(c.Request.Context()).Raw(`
     SELECT u.id, u.username, u.avatar_url, u.bio, u.created_at
     FROM users u JOIN (
       SELECT peer, MAX(id) AS last_id FROM (
         SELECT id, IF(sender_id=?,recipient_id,sender_id) AS peer
         FROM messages WHERE sender_id=? OR recipient_id=? ORDER BY id DESC LIMIT 500
       ) recent GROUP BY peer
     ) p ON p.peer=u.id ORDER BY p.last_id DESC`, uid, uid, uid).Scan(&peers).Error
	if err != nil {
		coreError(c, err)
		return
	}
	c.JSON(200, peers)
}

func (a *App) thread(c *gin.Context) {
	peer, ok := paramID(c, "peer")
	if !ok {
		return
	}
	uid := currentID(c)
	var messages []Message
	if a.db.WithContext(c.Request.Context()).Where("(sender_id = ? AND recipient_id = ?) OR (sender_id = ? AND recipient_id = ?)", uid, peer, peer, uid).Order("id DESC").Limit(50).Find(&messages).Error != nil {
		errorJSON(c, 500, "query_failed")
		return
	}
	for i, j := 0, len(messages)-1; i < j; i, j = i+1, j-1 {
		messages[i], messages[j] = messages[j], messages[i]
	}
	c.JSON(200, messages)
}

func (a *App) sendMessage(c *gin.Context) {
	peer, ok := paramID(c, "peer")
	if !ok {
		return
	}
	uid := currentID(c)
	if peer == uid {
		errorJSON(c, 400, "invalid_recipient")
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if c.ShouldBindJSON(&body) != nil {
		errorJSON(c, 400, "invalid_message")
		return
	}
	body.Body = strings.TrimSpace(body.Body)
	if len(body.Body) == 0 || len(body.Body) > 2000 {
		errorJSON(c, 400, "invalid_message")
		return
	}
	var n int64
	if err := a.db.WithContext(c.Request.Context()).Model(&Follow{}).Where("(follower_id = ? AND following_id = ?) OR (follower_id = ? AND following_id = ?)", uid, peer, peer, uid).Count(&n).Error; err != nil {
		coreError(c, err)
		return
	}
	if n == 0 {
		errorJSON(c, 403, "relationship_required")
		return
	}
	m := Message{SenderID: uid, RecipientID: peer, Body: body.Body}
	if a.db.WithContext(c.Request.Context()).Create(&m).Error != nil {
		errorJSON(c, 500, "send_failed")
		return
	}
	c.JSON(201, m)
}

func (a *App) notifications(c *gin.Context) {
	list := []Notification{}
	if a.db.WithContext(c.Request.Context()).Where("user_id = ?", currentID(c)).Order("id DESC").Limit(50).Find(&list).Error != nil {
		errorJSON(c, 500, "query_failed")
		return
	}
	c.JSON(200, list)
}

func (a *App) unreadCount(c *gin.Context) {
	stat, err := a.core.message.CountUnread(c.Request.Context(), int64(currentID(c)))
	if err != nil {
		coreError(c, err)
		return
	}
	c.JSON(200, gin.H{"count": stat.UnreadCount})
}

func (a *App) markNotificationsRead(c *gin.Context) {
	var body struct {
		ID *uint `json:"id"`
	}
	if c.ShouldBindJSON(&body) != nil {
		errorJSON(c, 400, "invalid_request")
		return
	}
	var ids []int64
	if body.ID != nil {
		ids = []int64{int64(*body.ID)}
	}
	if _, err := a.core.message.MarkRead(c.Request.Context(), int64(currentID(c)), ids); err != nil {
		coreError(c, err)
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (a *App) signalNotification(ctx context.Context, uid int64) {
	_ = a.withRedis(ctx, func(ctx context.Context) error {
		return a.redis.Publish(ctx, "notifications:"+strconv.FormatInt(uid, 10), "refresh").Err()
	})
}

var mentionPattern = regexp.MustCompile(`@[a-zA-Z0-9_]{3,40}`)

func (a *App) coreMentions(ctx context.Context, comment Comment) {
	names := mentionPattern.FindAllString(comment.Body, -1)
	if len(names) == 0 {
		return
	}
	for i := range names {
		names[i] = names[i][1:]
	}
	db := a.db.WithContext(ctx)
	var ids []uint
	if err := db.Model(&User{}).Where("username IN ? AND id <> ?", names, comment.UserID).Pluck("id", &ids).Error; err != nil {
		log.Printf("resolve comment mentions: %v", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	rows := make([]messagerepo.MessageModel, 0, len(ids))
	for _, id := range ids {
		key := fmt.Sprintf("comment:%d:mention:%d", comment.ID, id)
		rows = append(rows, messagerepo.MessageModel{
			UserID: int64(id), ActorID: int64(comment.UserID), ActorNickname: comment.User.Username, ActorAvatarURL: comment.User.AvatarURL,
			VideoID: &comment.VideoID, Type: "mention", Title: "提及", Content: "在评论中提到了你", EventID: &key,
		})
	}
	result := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows)
	if result.Error != nil {
		log.Printf("save comment mentions: %v", result.Error)
		return
	}
	if result.RowsAffected > 0 {
		_ = a.withRedis(ctx, func(ctx context.Context) error {
			_, err := a.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for _, id := range ids {
					pipe.Publish(ctx, "notifications:"+strconv.FormatUint(uint64(id), 10), "refresh")
				}
				return nil
			})
			return err
		})
	}
}

func (a *App) notificationStream(c *gin.Context) {
	channel := "notifications:" + strconv.FormatUint(uint64(currentID(c)), 10)
	var pubsub *redis.PubSub
	var messages <-chan *redis.Message
	subscribe := func() {
		if a.redis == nil {
			return
		}
		p := a.redis.Subscribe(c.Request.Context(), channel)
		ctx, cancel := context.WithTimeout(c.Request.Context(), a.state().cfg.RedisTimeout)
		_, err := p.Receive(ctx)
		cancel()
		if err != nil {
			p.Close()
			return
		}
		pubsub = p
		messages = p.Channel()
	}
	subscribe()
	defer func() {
		if pubsub != nil {
			pubsub.Close()
		}
	}()
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return
	}
	refresh := func() { fmt.Fprint(c.Writer, "event: notification\ndata: refresh\n\n"); flusher.Flush() }
	refresh()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.stopping:
			return
		case <-c.Request.Context().Done():
			return
		case <-ticker.C:
			// The database remains authoritative; periodic refresh also repairs lost
			// Pub/Sub signals after reconnect, regardless of whether Redis is healthy.
			refresh()
			if pubsub == nil {
				subscribe()
			}
		case _, open := <-messages:
			if !open {
				pubsub.Close()
				pubsub = nil
				messages = nil
				continue
			}
			refresh()
		}
	}
}
