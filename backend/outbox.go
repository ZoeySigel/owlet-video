package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	mq "github.com/ZoeySigel/owlet-video/backend/internal/infra/mq"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type event struct {
	ID   string    `json:"id"`
	Kind string    `json:"kind"`
	Data eventData `json:"data"`
}

// Preserve the existing wire format without round-tripping BIGINTs through
// float64. Only video publication originates in the transactional outbox.
type eventData struct {
	VideoID uint `json:"videoId"`
	UserID  uint `json:"userId"`
}

func enqueueVideo(tx *gorm.DB, videoID, userID uint) error {
	e := event{ID: uuid.NewString(), Kind: "video.published", Data: eventData{VideoID: videoID, UserID: userID}}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return tx.Create(&Outbox{ID: e.ID, Kind: e.Kind, Payload: b}).Error
}

const outboxBatchSize = 128

func (a *App) publishOutbox(ctx context.Context, conn *amqp.Connection, ch *amqp.Channel, confirm <-chan amqp.Confirmation) error {
	returned := ch.NotifyReturn(make(chan amqp.Return, outboxBatchSize))
	for ctx.Err() == nil {
		n, err := a.relayOutboxBatch(ctx, func(batchCtx context.Context, rows []Outbox) error {
			// PublishWithContext does not interrupt a blocked socket write.
			stop := context.AfterFunc(batchCtx, func() { _ = conn.CloseDeadline(time.Now()) })
			defer stop()
			return sendOutboxBatch(batchCtx, ch, confirm, returned, rows)
		})
		if err != nil {
			return err
		}
		if n == 0 {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	return nil
}

// One transaction owns a bounded batch through broker confirmation. READ
// COMMITTED avoids locking gaps where the API inserts new events. Rollback
// or loss of the MySQL session releases the claim without a lease sweeper.
// A crash after the broker accepted a message can still replay its original ID.
func (a *App) relayOutboxBatch(parent context.Context, send func(context.Context, []Outbox) error) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var rows []Outbox
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A filesort can lock the entire pending set before applying LIMIT.
		// InnoDB appends the primary key (id) to this secondary index.
		if err := tx.Raw(`SELECT * FROM outboxes FORCE INDEX (idx_outbox_pending_created)
            WHERE published_at IS NULL ORDER BY created_at, id
            LIMIT ? FOR UPDATE SKIP LOCKED`, outboxBatchSize).Scan(&rows).Error; err != nil || len(rows) == 0 {
			return err
		}
		ids := make([]string, len(rows))
		for i := range rows {
			ids[i] = rows[i].ID
		}
		if err := send(ctx, rows); err != nil {
			return err
		}
		result := tx.Model(&Outbox{}).Where("id IN ? AND published_at IS NULL", ids).Update("published_at", time.Now())
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(ids)) {
			return errors.New("outbox batch changed during delivery")
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	return len(rows), nil
}

func sendOutboxBatch(ctx context.Context, ch *amqp.Channel, confirm <-chan amqp.Confirmation, returned <-chan amqp.Return, rows []Outbox) error {
	first := ch.GetNextPublishSeqNo()
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := ch.PublishWithContext(ctx, "owlet.events", "events", true, false, amqp.Publishing{DeliveryMode: amqp.Persistent, ContentType: "application/json", MessageId: row.ID, Body: row.Payload}); err != nil {
			return err
		}
	}
	return mq.AwaitConfirm(ctx, confirm, returned, first, len(rows))
}

func handleDelivery(ctx context.Context, d amqp.Delivery, process func(context.Context, event) error, publish func(context.Context, string, string, amqp.Publishing) error) error {
	var e event
	if err := json.Unmarshal(d.Body, &e); err != nil || e.ID == "" || e.Kind == "" || (e.Kind == "video.published" && e.Data.VideoID == 0) {
		return d.Reject(false)
	}
	if err := process(ctx, e); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("event %q failed: %v", e.ID, err)
		var attempt int64
		switch raw := d.Headers["attempt"].(type) {
		case nil:
		case int32:
			attempt = int64(raw)
		case int64:
			attempt = raw
		default:
			return d.Reject(false)
		}
		if attempt < 0 || attempt >= 3 {
			return d.Reject(false)
		}
		err := publish(ctx, "", "owlet.retry", amqp.Publishing{
			DeliveryMode: amqp.Persistent, ContentType: "application/json",
			MessageId: e.ID, Body: d.Body, Headers: amqp.Table{"attempt": int32(attempt + 1)},
		})
		if err != nil {
			return err
		}
	}
	return d.Ack(false)
}

func (a *App) processEvent(ctx context.Context, e event) error {
	videoID := e.Data.VideoID
	if e.Kind == "video.published" {
		var v Video
		err := a.db.WithContext(ctx).First(&v, videoID).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			// Moderated before delivery. Restoring it enqueues a new event.
		case err != nil:
			return err
		default:
			if err := a.publishCoreVideo(ctx, v); err != nil {
				return err
			}
		}
	}
	if videoID > 0 {
		a.invalidateVideo(videoID)
	}

	// Older workers recorded receipts before relaying. A prior marker cannot
	// prove delivery, so replay idempotent fanout/embedding and upsert only
	// after confirmation. No SQL transaction spans the broker round trip.
	return a.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&ProcessedEvent{ID: e.ID}).Error
}
