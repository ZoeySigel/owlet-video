package inframq

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	applicationvideo "github.com/ZoeySigel/owlet-video/backend/internal/application/video"
	amqp "github.com/rabbitmq/amqp091-go"
)

type Config struct {
	URL                   string
	InteractionExchange   string
	ActionChangedQueue    string
	ActionChangedRouting  string
	VideoExchange         string
	VideoPublishedQueue   string
	VideoEmbeddingQueue   string
	VideoPublishedRouting string
}

func (c Config) defaults() Config {
	c.URL = strings.TrimSpace(c.URL)
	c.InteractionExchange = cmp.Or(strings.TrimSpace(c.InteractionExchange), "owlet.core.interaction")
	c.ActionChangedQueue = cmp.Or(strings.TrimSpace(c.ActionChangedQueue), "owlet.core.action_changed")
	c.ActionChangedRouting = cmp.Or(strings.TrimSpace(c.ActionChangedRouting), "interaction.action_changed")
	c.VideoExchange = cmp.Or(strings.TrimSpace(c.VideoExchange), "owlet.core.video")
	c.VideoPublishedQueue = cmp.Or(strings.TrimSpace(c.VideoPublishedQueue), "owlet.core.published")
	c.VideoEmbeddingQueue = cmp.Or(strings.TrimSpace(c.VideoEmbeddingQueue), "owlet.core.embedding")
	c.VideoPublishedRouting = cmp.Or(strings.TrimSpace(c.VideoPublishedRouting), "video.published")
	return c
}

type RabbitMQ struct {
	conn       *amqp.Connection
	consumer   *amqp.Channel
	publishers chan *Publisher
	config     Config
}

func (r *RabbitMQ) Done() <-chan *amqp.Error {
	return r.conn.NotifyClose(make(chan *amqp.Error, 1))
}

func NewRabbitMQ(cfg Config) (*RabbitMQ, error) {
	cfg = cfg.defaults()
	if cfg.URL == "" {
		return nil, errors.New("rabbitmq url is empty")
	}
	conn, err := amqp.Dial(cfg.URL)
	if err != nil {
		return nil, err
	}
	client := &RabbitMQ{conn: conn, config: cfg, publishers: make(chan *Publisher, 4)}
	if err := client.setup(); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

func (r *RabbitMQ) setup() error {
	ch, err := r.conn.Channel()
	if err != nil {
		return err
	}
	r.consumer = ch
	cfg := r.config
	for _, exchange := range []string{cfg.InteractionExchange, cfg.VideoExchange} {
		if err := ch.ExchangeDeclare(exchange, "topic", true, false, false, false, nil); err != nil {
			return err
		}
	}
	for _, binding := range []struct{ queue, key, exchange string }{
		{cfg.ActionChangedQueue, cfg.ActionChangedRouting, cfg.InteractionExchange},
		{cfg.VideoPublishedQueue, cfg.VideoPublishedRouting, cfg.VideoExchange},
		{cfg.VideoEmbeddingQueue, cfg.VideoPublishedRouting, cfg.VideoExchange},
	} {
		// A new DLX argument would conflict with existing queue declarations.
		// Park failures through the default exchange with publisher confirms.
		for _, queue := range []string{binding.queue, binding.queue + ".dead"} {
			if _, err := ch.QueueDeclare(queue, true, false, false, false, nil); err != nil {
				return err
			}
		}
		if err := ch.QueueBind(binding.queue, binding.key, binding.exchange, false, nil); err != nil {
			return err
		}
	}
	if err := ch.Qos(4, 0, false); err != nil {
		return err
	}
	for range cap(r.publishers) {
		p, err := NewPublisher(r.conn)
		if err != nil {
			return err
		}
		r.publishers <- p
	}
	return nil
}

func (r *RabbitMQ) Close() error {
	if r == nil || r.conn == nil {
		return nil
	}
	return r.conn.CloseDeadline(time.Now().Add(3 * time.Second))
}

func (r *RabbitMQ) PublishVideoPublished(ctx context.Context, event *applicationvideo.PublishedEvent) error {
	if event == nil {
		return nil
	}
	content, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return r.publish(ctx, r.config.VideoExchange, r.config.VideoPublishedRouting, amqp.Publishing{
		ContentType: "application/json", DeliveryMode: amqp.Persistent,
		MessageId: event.EventID, Timestamp: time.Now(), Body: content,
	})
}

// Keep concurrent publishes isolated even for duplicate message IDs.
func (r *RabbitMQ) publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case p := <-r.publishers:
		defer func() { r.publishers <- p }()
		return p.Publish(ctx, exchange, key, msg)
	}
}
