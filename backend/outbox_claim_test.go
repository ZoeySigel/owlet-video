package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"
)

func claimFixture(t *testing.T, n int) (*App, []Outbox) {
	t.Helper()
	db := isolatedCoreDB(t)
	if err := db.AutoMigrate(&Outbox{}); err != nil {
		t.Fatal(err)
	}
	rows := make([]Outbox, n)
	for i := range rows {
		id := fmt.Sprintf("event-%04d", i)
		payload, err := json.Marshal(event{ID: id, Kind: "test.claim"})
		if err != nil {
			t.Fatal(err)
		}
		rows[i] = Outbox{ID: id, Kind: "test.claim", Payload: payload, CreatedAt: time.Unix(1700000000, 0)}
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return &App{db: db}, rows
}

func expectOutboxBatch(want []Outbox) func(context.Context, []Outbox) error {
	return func(_ context.Context, got []Outbox) error {
		if len(got) != len(want) {
			return fmt.Errorf("got %d events, want %d", len(got), len(want))
		}
		for i, row := range got {
			if row.ID != want[i].ID || !bytes.Equal(row.Payload, want[i].Payload) {
				return fmt.Errorf("event %d: got %q %s, want %q %s", i, row.ID, row.Payload, want[i].ID, want[i].Payload)
			}
		}
		return nil
	}
}

// Run a second relay on a separate connection while the first is waiting
// for confirms. No sleep or race against the scheduler is required.
func TestOutboxConcurrentWorkersAndReclaim(t *testing.T) {
	first, rows := claimFixture(t, 2*outboxBatchSize)
	second := &App{db: first.db}
	failed := errors.New("lost publisher confirmation")
	n, err := first.relayOutboxBatch(t.Context(), func(ctx context.Context, batch []Outbox) error {
		if err := expectOutboxBatch(rows[:outboxBatchSize])(ctx, batch); err != nil {
			return err
		}
		sent, err := second.relayOutboxBatch(ctx, expectOutboxBatch(rows[outboxBatchSize:]))
		if err != nil || sent != outboxBatchSize {
			return fmt.Errorf("second worker sent %d: %v", sent, err)
		}
		// An API insert between locked keys must not wait for broker I/O.
		extra := Outbox{ID: "event-0000-extra", Kind: "test.claim", Payload: []byte(`{"id":"event-0000-extra","kind":"test.claim"}`), CreatedAt: rows[0].CreatedAt}
		if err := second.db.WithContext(ctx).Create(&extra).Error; err != nil {
			return err
		}
		sent, err = second.relayOutboxBatch(ctx, expectOutboxBatch([]Outbox{extra}))
		if err != nil || sent != 1 {
			return fmt.Errorf("new event sent %d: %v", sent, err)
		}
		return failed
	})
	if n != 0 || !errors.Is(err, failed) {
		t.Fatalf("unconfirmed batch: %d %v", n, err)
	}
	n, err = second.relayOutboxBatch(t.Context(), expectOutboxBatch(rows[:outboxBatchSize]))
	if n != outboxBatchSize || err != nil {
		t.Fatalf("reclaim: %d %v", n, err)
	}
	if n, err = second.relayOutboxBatch(t.Context(), expectOutboxBatch(nil)); n != 0 || err != nil {
		t.Fatalf("unexpected replay: %d %v", n, err)
	}
}

// Simulate a crash after the broker accepted the message. Terminate only
// the pinned connection to this test's private schema, before its SQL mark.
func TestOutboxSessionLossAfterDelivery(t *testing.T) {
	app, rows := claimFixture(t, 2)
	var disconnected bool
	err := app.db.Connection(func(conn *gorm.DB) error {
		var id uint64
		if err := conn.Raw("SELECT CONNECTION_ID()").Row().Scan(&id); err != nil {
			return err
		}
		worker := &App{db: conn}
		_, err := worker.relayOutboxBatch(t.Context(), func(ctx context.Context, batch []Outbox) error {
			if err := expectOutboxBatch(rows)(ctx, batch); err != nil {
				return err
			}
			if err := app.db.WithContext(ctx).Exec(fmt.Sprintf("KILL CONNECTION %d", id)).Error; err != nil {
				return err
			}
			disconnected = true
			return nil
		})
		return err
	})
	if !disconnected || err == nil {
		t.Fatalf("session loss not observed: %v", err)
	}
	if n, err := app.relayOutboxBatch(t.Context(), expectOutboxBatch(rows)); n != len(rows) || err != nil {
		t.Fatalf("after crash: %d %v", n, err)
	}
}
