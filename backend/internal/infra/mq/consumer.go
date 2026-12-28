package inframq

import (
	"context"
	"encoding/json"
	"log"
	"time"

	applicationinteraction "github.com/ZoeySigel/owlet-video/backend/internal/application/interaction"
	applicationvideo "github.com/ZoeySigel/owlet-video/backend/internal/application/video"
	inframetrics "github.com/ZoeySigel/owlet-video/backend/internal/infra/metrics"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Kept to drain actions published before the switch to transactional writes.
func (r *RabbitMQ) ConsumeActionChanged(ctx context.Context, handler func(context.Context, *applicationinteraction.ActionChangedEvent) error) error {
	return consume(ctx, r, r.config.ActionChangedQueue, "mq_action_changed", handler)
}

func (r *RabbitMQ) ConsumeVideoPublished(ctx context.Context, handler func(context.Context, *applicationvideo.PublishedEvent) error) error {
	return consume(ctx, r, r.config.VideoPublishedQueue, "mq_video_published", handler)
}

func (r *RabbitMQ) ConsumeVideoPublishedForEmbedding(ctx context.Context, handler func(context.Context, *applicationvideo.PublishedEvent) error) error {
	return consume(ctx, r, r.config.VideoEmbeddingQueue, "mq_video_embedding", handler)
}

func consume[T any](ctx context.Context, r *RabbitMQ, queue, metric string, handler func(context.Context, *T) error) error {
	deliveries, err := r.consumer.ConsumeWithContext(ctx, queue, "", false, false, false, false, nil)
	if err != nil {
		return err
	}

	go func() {
		// A removed queue may cancel just this consumer while its connection
		// remains alive. Force topology recovery via the supervisor.
		defer func() {
			if ctx.Err() == nil {
				_ = r.conn.CloseDeadline(time.Now())
			}
		}()
		for d := range deliveries {
			if ctx.Err() != nil {
				return
			}
			err := handle(ctx, d.Body, metric, handler, time.Second)
			if ctx.Err() != nil {
				return
			} // shutdown leaves it unacked
			if err != nil {
				log.Printf("parking failed delivery queue=%s id=%q: %v", queue, d.MessageId, err)
				if err := r.publish(ctx, "", queue+".dead", amqp.Publishing{
					DeliveryMode: amqp.Persistent, ContentType: d.ContentType, MessageId: d.MessageId,
					Timestamp: d.Timestamp, Body: d.Body, Headers: d.Headers,
				}); err != nil {
					return // closing the connection requeues the original
				}
			}
			if err := d.Ack(false); err != nil {
				return
			}
		}
	}()
	return nil
}

// Retry in place to preserve ordering and avoid a tight nack/requeue loop.
// Malformed JSON cannot be fixed by repeating the same delivery.
func handle[T any](ctx context.Context, body []byte, metric string, handler func(context.Context, *T) error, backoff time.Duration) error {
	start := time.Now()
	var event T
	if err := json.Unmarshal(body, &event); err != nil {
		inframetrics.ObserveWorkerJob(metric+"_decode", time.Since(start), err)
		return err
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		start = time.Now()
		err := handler(ctx, &event)
		inframetrics.ObserveWorkerJob(metric+"_consume", time.Since(start), err)
		if err == nil || attempt == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff << attempt):
		}
	}
}
