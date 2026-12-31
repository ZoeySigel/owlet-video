package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

func TestOutboxBatchConfirmsAndRetries(t *testing.T) {
	url := os.Getenv("TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("TEST_RABBITMQ_URL not set")
	}
	a := &App{db: isolatedCoreDB(t)}
	if err := a.db.AutoMigrate(&Outbox{}, &ProcessedEvent{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := dialBroker(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err = declareBroker(ch); err != nil {
		t.Fatal(err)
	}
	if err = ch.Confirm(false); err != nil {
		t.Fatal(err)
	}
	// Observe the actual wire identities on an exclusive test queue.
	audit, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = ch.QueueBind(audit.Name, "events", "owlet.events", false, nil); err != nil {
		t.Fatal(err)
	}
	confirms := ch.NotifyPublish(make(chan amqp.Confirmation, outboxBatchSize))
	returned := ch.NotifyReturn(make(chan amqp.Return, outboxBatchSize))
	rows := make([]Outbox, outboxBatchSize)
	ids := make([]string, len(rows))
	for i := range rows {
		id := uuid.NewString()
		raw, _ := json.Marshal(event{ID: id, Kind: "test.batch"})
		rows[i] = Outbox{ID: id, Kind: "test.batch", Payload: raw}
		ids[i] = id
	}
	if err = a.db.Create(rows[:1]).Error; err != nil {
		t.Fatal(err)
	}
	relay := func(confirm <-chan amqp.Confirmation) (int, error) {
		return a.relayOutboxBatch(ctx, func(ctx context.Context, batch []Outbox) error {
			return sendOutboxBatch(ctx, ch, confirm, returned, batch)
		})
	}
	// A closed confirmation stream must never mark uncertain messages sent.
	closed := make(chan amqp.Confirmation)
	close(closed)
	if _, err = relay(closed); err == nil {
		t.Fatal("accepted missing confirmation")
	}
	var n int64
	a.db.Model(&Outbox{}).Where("id IN ? AND published_at IS NOT NULL", ids).Count(&n)
	if n != 0 {
		t.Fatal("marked unconfirmed batch published")
	}
	// Drain the real confirmation for that deliberately uncertain attempt.
	select {
	case <-confirms:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := a.db.Create(rows[1:]).Error; err != nil {
		t.Fatal(err)
	}
	if sent, err := relay(confirms); err != nil || sent != len(rows) {
		t.Fatalf("retry sent %d: %v", sent, err)
	}
	if sent, err := relay(confirms); err != nil || sent != 0 {
		t.Fatalf("confirmed rows replayed: %d %v", sent, err)
	}
	a.db.Model(&Outbox{}).Where("id IN ? AND published_at IS NOT NULL", ids).Count(&n)
	if n != int64(len(rows)) {
		t.Fatalf("published=%d", n)
	}
	// The message whose confirmation was lost must appear twice with
	// exactly the same ID and bytes. All other messages appear once.
	seen := make(map[string]int)
	for range len(rows) + 1 {
		msg, ok, err := ch.Get(audit.Name, true)
		if err != nil || !ok {
			t.Fatalf("missing delivery: %v", err)
		}
		var e event
		if err := json.Unmarshal(msg.Body, &e); err != nil || e.ID != msg.MessageId {
			t.Fatalf("event/message ID mismatch: %v", err)
		}
		seen[e.ID]++
		if e.ID == rows[0].ID && !bytes.Equal(msg.Body, rows[0].Payload) {
			t.Fatal("retry payload changed")
		}
	}
	for i, id := range ids {
		want := 1
		if i == 0 {
			want++
		}
		if seen[id] != want {
			t.Fatalf("event %s delivered %d times, want %d", id, seen[id], want)
		}
	}

	// Repeated consumer calls must still leave just one receipt per event.
	for _, row := range rows {
		var e event
		if err = json.Unmarshal(row.Payload, &e); err != nil {
			t.Fatal(err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			if err = a.processEvent(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.db.Model(&ProcessedEvent{}).Where("id IN ?", ids).Count(&n)
	if n != int64(len(rows)) {
		t.Fatalf("deduplicated=%d", n)
	}
}
