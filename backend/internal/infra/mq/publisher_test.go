package inframq

import (
	"context"
	"errors"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestAwaitConfirm(t *testing.T) {
	first := amqp.Confirmation{DeliveryTag: 9, Ack: true}
	next := amqp.Confirmation{DeliveryTag: 10, Ack: true}
	for _, tc := range []struct {
		name             string
		last             amqp.Confirmation
		returned, closed bool
		want             error
	}{
		{"ordered", next, false, false, nil},
		{"late duplicate", first, false, false, ErrUnconfirmed},
		{"wrong sequence", amqp.Confirmation{DeliveryTag: 11, Ack: true}, false, false, ErrUnconfirmed},
		{"nack", amqp.Confirmation{DeliveryTag: 10}, false, false, ErrUnconfirmed},
		{"ack despite return", next, true, false, ErrUnroutable},
		{"closed", next, false, true, ErrUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			confirms := make(chan amqp.Confirmation, 2)
			returns := make(chan amqp.Return, 1)
			confirms <- first
			if tc.returned {
				returns <- amqp.Return{}
			}
			if tc.closed {
				close(confirms)
			} else {
				confirms <- tc.last
			}
			if err := AwaitConfirm(t.Context(), confirms, returns, 9, 2); !errors.Is(err, tc.want) {
				t.Fatalf("result = %v, want %v", err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := AwaitConfirm(ctx, nil, nil, 1, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting after cancellation: %v", err)
	}
}

func TestConsumerBackoff(t *testing.T) {
	failure := errors.New("dependency failed")
	attempts := 0
	alwaysFails := func(context.Context, *int) error { attempts++; return failure }
	if err := handle(t.Context(), []byte("{"), "test", alwaysFails, 0); err == nil || attempts != 0 {
		t.Fatalf("malformed event retried %d times: %v", attempts, err)
	}
	if err := handle(t.Context(), []byte("5"), "test", alwaysFails, 0); !errors.Is(err, failure) || attempts != 4 {
		t.Fatalf("retry limit %d, err = %v", attempts, err)
	}
	attempts = 0
	if err := handle(t.Context(), []byte("5"), "test", func(context.Context, *int) error {
		attempts++
		if attempts == 1 {
			return failure
		}
		return nil
	}, 0); err != nil || attempts != 2 {
		t.Fatalf("did not recover after transient error: %d, %v", attempts, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := handle(ctx, []byte("5"), "test", func(context.Context, *int) error {
		cancel()
		return failure
	}, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("backoff ignored shutdown: %v", err)
	}
}
