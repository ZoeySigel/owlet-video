package inframq

import (
	"context"
	"errors"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

var (
	ErrUnroutable  = errors.New("broker returned unroutable publication")
	ErrUnconfirmed = errors.New("broker confirmation missing or mismatched")
)

// AwaitConfirm checks a contiguous batch on an exclusively owned channel.
// RabbitMQ returns mandatory messages before confirming them, but the client
// delivers these signals on separate buffered streams. An ack alone is
// insufficient. Discard the channel after an error to isolate late confirms.
func AwaitConfirm(ctx context.Context, confirms <-chan amqp.Confirmation, returns <-chan amqp.Return, first uint64, count int) error {
	for i := range count {
		select {
		case _, open := <-returns:
			if !open {
				return ErrUnconfirmed
			}
			return ErrUnroutable
		case ack, open := <-confirms:
			if !open || !ack.Ack || ack.DeliveryTag != first+uint64(i) {
				return ErrUnconfirmed
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case _, open := <-returns:
		if !open {
			return ErrUnconfirmed
		}
		return ErrUnroutable
	default:
		return ctx.Err()
	}
}

// Publisher owns a single channel and must only be used by one goroutine at a time.
type Publisher struct {
	conn     *amqp.Connection
	ch       *amqp.Channel
	confirms <-chan amqp.Confirmation
	returns  <-chan amqp.Return
}

func NewPublisher(conn *amqp.Connection) (*Publisher, error) {
	ch, err := conn.Channel()
	if err != nil {
		return nil, err
	}
	if err := ch.Confirm(false); err != nil {
		return nil, err
	}
	return &Publisher{
		conn: conn, ch: ch,
		confirms: ch.NotifyPublish(make(chan amqp.Confirmation, 1)),
		returns:  ch.NotifyReturn(make(chan amqp.Return, 1)),
	}, nil
}

func (p *Publisher) Publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// amqp091-go ignores context during socket writes. A stuck socket or
	// uncertain channel must end this session for the supervisor to restart.
	interrupt := context.AfterFunc(ctx, func() { _ = p.conn.CloseDeadline(time.Now()) })
	defer interrupt()
	tag := p.ch.GetNextPublishSeqNo()
	err := p.ch.Publish(exchange, key, true, false, msg)
	if err == nil {
		err = AwaitConfirm(ctx, p.confirms, p.returns, tag, 1)
	}
	if err != nil {
		_ = p.conn.CloseDeadline(time.Now())
	}
	return err
}
