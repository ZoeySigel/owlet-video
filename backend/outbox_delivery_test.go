package main

import (
	"context"
	"errors"
	"strconv"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

type eventAcks struct{ acked, rejected, requeued bool }

func (a *eventAcks) Ack(uint64, bool) error { a.acked = true; return nil }
func (a *eventAcks) Reject(_ uint64, requeue bool) error {
	a.rejected = true
	a.requeued = requeue
	return nil
}
func (a *eventAcks) Nack(_ uint64, _ bool, requeue bool) error { a.requeued = requeue; return nil }

func TestOutboxRetryNeedsConfirmation(t *testing.T) {
	failure := errors.New("broker retry not confirmed")
	for _, tc := range []struct {
		name                       string
		attempt                    any
		publishErr                 error
		acked, rejected, published bool
	}{
		{"confirmed", int64(2), nil, true, false, true},
		{"uncertain", int32(2), failure, false, false, true},
		{"limit", int32(3), nil, false, true, false},
		{"invalid header", int64(-1), nil, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acks := &eventAcks{}
			d := amqp.Delivery{Acknowledger: acks, Headers: amqp.Table{"attempt": tc.attempt}, Body: []byte(`{"id":"x","kind":"video.published","data":{"videoId":42,"userId":19}}`)}
			published := false
			err := handleDelivery(t.Context(), d, func(_ context.Context, e event) error {
				if e.Data.VideoID != 42 || e.Data.UserID != 19 {
					t.Fatalf("payload changed: %+v", e)
				}
				return errors.New("transient")
			}, func(_ context.Context, exchange, key string, msg amqp.Publishing) error {
				published = true
				if exchange != "" || key != "owlet.retry" || msg.Headers["attempt"] != int32(3) || msg.MessageId != "x" || string(msg.Body) != string(d.Body) || msg.DeliveryMode != amqp.Persistent {
					t.Fatalf("lost retry metadata: %+v", msg)
				}
				if acks.acked {
					t.Fatal("early acknowledgement")
				}
				return tc.publishErr
			})
			if !errors.Is(err, tc.publishErr) || published != tc.published || acks.acked != tc.acked || acks.rejected != tc.rejected || acks.requeued {
				t.Fatalf("result = %v, published = %t, ack = %+v", err, published, acks)
			}
		})
	}
}

func TestOutboxVideoID(t *testing.T) {
	for _, body := range []string{
		`{"id":"x","kind":"video.published"}`,
		`{"id":"x","kind":"video.published","data":{"videoId":-4}}`,
		`{"id":"x","kind":"video.published","data":{"videoId":1.5}}`,
	} {
		acks := &eventAcks{}
		if err := handleDelivery(t.Context(), amqp.Delivery{Acknowledger: acks, Body: []byte(body)}, nil, nil); err != nil || !acks.rejected || acks.requeued {
			t.Fatalf("malformed message not rejected: %s, %v", body, err)
		}
	}
	if strconv.IntSize < 64 {
		return
	}
	acks := &eventAcks{}
	d := amqp.Delivery{Acknowledger: acks, Body: []byte(`{"id":"x","kind":"video.published","data":{"videoId":9007199254740993}}`)}
	if err := handleDelivery(t.Context(), d, func(_ context.Context, e event) error {
		if uint64(e.Data.VideoID) != 9007199254740993 {
			t.Fatalf("lost precision: %v", e.Data.VideoID)
		}
		return nil
	}, nil); err != nil || !acks.acked {
		t.Fatalf("valid event failed: %v", err)
	}
}
