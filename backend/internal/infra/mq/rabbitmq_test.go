package inframq

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	video "github.com/ZoeySigel/owlet-video/backend/internal/application/video"
	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Only touch test-owned queues and exchanges. Observe them through an
// independent connection so a deliberate worker disconnect cannot mask loss.
func testBroker(t *testing.T) (*RabbitMQ, *amqp.Channel) {
	t.Helper()
	url := os.Getenv("TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("TEST_RABBITMQ_URL not set")
	}
	prefix := "test." + uuid.NewString()
	cfg := Config{URL: url,
		InteractionExchange: prefix + ".interaction", ActionChangedQueue: prefix + ".action",
		VideoExchange: prefix + ".video", VideoPublishedQueue: prefix + ".published", VideoEmbeddingQueue: prefix + ".embedding",
	}
	control, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Close() })
	ch, err := control.Channel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, q := range []string{cfg.ActionChangedQueue, cfg.VideoPublishedQueue, cfg.VideoEmbeddingQueue} {
			_, _ = ch.QueueDelete(q, false, false, false)
			_, _ = ch.QueueDelete(q+".dead", false, false, false)
		}
		_ = ch.ExchangeDelete(cfg.VideoExchange, false, false)
		_ = ch.ExchangeDelete(cfg.InteractionExchange, false, false)
	})
	r, err := NewRabbitMQ(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, ch
}

func TestRabbitMQMandatoryReturn(t *testing.T) {
	r, _ := testBroker(t)
	err := r.publish(t.Context(), "", r.config.VideoPublishedQueue+".absent", amqp.Publishing{Body: []byte("test")})
	if !errors.Is(err, ErrUnroutable) {
		t.Fatalf("no route still acknowledged: %v", err)
	}
}

func TestRabbitMQPoisonMessageAndCancellation(t *testing.T) {
	r, control := testBroker(t)
	done := r.Done()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	q := r.config.VideoPublishedQueue
	handled := make(chan int64, 2)
	if err := r.ConsumeVideoPublished(ctx, func(_ context.Context, e *video.PublishedEvent) error {
		handled <- e.VideoID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.publish(ctx, "", q, amqp.Publishing{MessageId: "bad", Body: []byte("{")}); err != nil {
		t.Fatal(err)
	}
	if err := r.PublishVideoPublished(ctx, &video.PublishedEvent{EventID: "ok", VideoID: 17}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-handled:
		if id != 17 {
			t.Fatalf("unexpected delivery %d", id)
		}
	case <-ctx.Done():
		t.Fatal("bad message blocked valid publication")
	}
	d, ok, err := control.Get(q+".dead", true)
	if err != nil || !ok || string(d.Body) != "{" || d.MessageId != "bad" || d.DeliveryMode != amqp.Persistent {
		t.Fatalf("missing durable failed delivery: %+v, %v", d, err)
	}
	if _, err := control.QueueDelete(q, false, false, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("consumer cancellation did not reach supervisor")
	}
}

func TestRabbitMQFailedParkingRequeuesOriginal(t *testing.T) {
	r, control := testBroker(t)
	done := r.Done()
	q := r.config.VideoPublishedQueue
	if _, err := control.QueueDelete(q+".dead", false, false, false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := r.ConsumeVideoPublished(ctx, func(context.Context, *video.PublishedEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := control.Publish("", q, true, false, amqp.Publishing{MessageId: "bad", Body: []byte("{")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("missing parking queue left unhealthy consumer running")
	}
	for {
		d, ok, err := control.Get(q, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if !d.Redelivered || d.MessageId != "bad" {
				t.Fatalf("unexpected redelivery: %+v", d)
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("original lost on failed parking")
		case <-time.After(20 * time.Millisecond):
		}
	}
}
