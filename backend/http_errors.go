package main

import (
	"errors"
	"log"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	feed "github.com/ZoeySigel/owlet-video/backend/internal/domain/feed"
	interaction "github.com/ZoeySigel/owlet-video/backend/internal/domain/interaction"
	message "github.com/ZoeySigel/owlet-video/backend/internal/domain/message"
	recommendation "github.com/ZoeySigel/owlet-video/backend/internal/domain/recommendation"
	relation "github.com/ZoeySigel/owlet-video/backend/internal/domain/relation"
	video "github.com/ZoeySigel/owlet-video/backend/internal/domain/video"
)

// Only emit known public errors. A driver's message can contain SQL,
// connection details or untrusted input even when it wraps a domain error.
func coreError(c *gin.Context, err error) {
	for _, group := range []struct {
		status int
		causes []error
	}{
		{401, []error{feed.ErrViewerRequired}},
		{410, []error{feed.ErrCursorExpired}},
		{403, []error{interaction.ErrCommentPermissionDenied, video.ErrVideoPermissionDenied, relation.ErrFollowSelfForbidden}},
		{404, []error{interaction.ErrVideoNotFound, interaction.ErrCommentNotFound, video.ErrVideoNotFound, relation.ErrTargetUserNotFound, relation.ErrFollowNotFound, message.ErrMessageNotFound, gorm.ErrRecordNotFound}},
		{409, []error{interaction.ErrCommentIdempotencyConflict}},
		{400, []error{feed.ErrInvalidCursor, feed.ErrInvalidLimit, feed.ErrUnsupportedScene, interaction.ErrIdempotencyKeyTooLong, interaction.ErrEmptyCommentContent, interaction.ErrCommentContentTooLong, relation.ErrIdempotencyKeyTooLong, message.ErrInvalidMessageID, recommendation.ErrInvalidCursor, recommendation.ErrRequestIDTooLong}},
	} {
		for _, cause := range group.causes {
			if errors.Is(err, cause) {
				errorJSON(c, group.status, cause.Error())
				return
			}
		}
	}
	log.Printf("operation failed on %s: %v", c.FullPath(), err)
	errorJSON(c, 503, "operation_failed")
}
