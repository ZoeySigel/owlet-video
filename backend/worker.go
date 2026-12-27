package main

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	mq "github.com/ZoeySigel/owlet-video/backend/internal/infra/mq"
	amqp "github.com/rabbitmq/amqp091-go"
)

func declareBroker(ch *amqp.Channel) error {
	if err := ch.ExchangeDeclare("owlet.events", "topic", true, false, false, false, nil); err != nil {
		return err
	}
	if err := ch.ExchangeDeclare("owlet.dlx", "direct", true, false, false, false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare("owlet.events", true, false, false, false, amqp.Table{"x-dead-letter-exchange": "owlet.dlx"}); err != nil {
		return err
	}
	if err := ch.QueueBind("owlet.events", "events", "owlet.events", false, nil); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare("owlet.retry", true, false, false, false, amqp.Table{"x-message-ttl": int32(10000), "x-dead-letter-exchange": "owlet.events", "x-dead-letter-routing-key": "events"}); err != nil {
		return err
	}
	if _, err := ch.QueueDeclare("owlet.dead", true, false, false, false, nil); err != nil {
		return err
	}
	return ch.QueueBind("owlet.dead", "events", "owlet.dlx", false, nil)
}

// Reconnect extension outbox broker sessions with capped exponential backoff.
func (a *App) runWorker(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := a.runBrokerSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			return nil
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		wait := delay + time.Duration(rand.IntN(250))*time.Millisecond
		log.Printf("broker session unavailable; retrying in %s", wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		delay = min(delay*2, 30*time.Second)
	}
	return nil
}
func dialBroker(ctx context.Context, url string) (*amqp.Connection, error) {
	var transport net.Conn
	conn, err := amqp.DialConfig(url, amqp.Config{Heartbeat: 10 * time.Second, Dial: func(network, addr string) (net.Conn, error) {
		var e error
		transport, e = (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, addr)
		if e == nil {
			e = transport.SetDeadline(time.Now().Add(3 * time.Second))
			if e != nil {
				transport.Close()
			}
		}
		return transport, e
	}})
	if err != nil {
		if transport != nil {
			transport.Close()
		}
		return nil, err
	}
	if transport != nil {
		_ = transport.SetDeadline(time.Time{})
	}
	return conn, nil
}
func (a *App) runBrokerSession(ctx context.Context) error {
	conn, err := dialBroker(ctx, a.cfg.RabbitURL)
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := declareBroker(ch); err != nil {
		return err
	}
	if err := ch.Confirm(false); err != nil {
		return err
	}
	confirm := ch.NotifyPublish(make(chan amqp.Confirmation, outboxBatchSize))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errCh := make(chan error, eventConsumers+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); errCh <- a.publishOutbox(workCtx, conn, ch, confirm) }()
	for i := 0; i < eventConsumers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errCh <- a.consumeEvents(workCtx, conn) }()
	}
	select {
	case <-ctx.Done():
		err = nil
	case err = <-errCh:
	}
	cancel()
	_ = conn.CloseDeadline(time.Now().Add(3 * time.Second))
	wg.Wait()
	return err
}

const eventConsumers = 4

func (a *App) consumeEvents(ctx context.Context, conn *amqp.Connection) error {
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := ch.Qos(4, 0, false); err != nil {
		return err
	}
	retry, err := mq.NewPublisher(conn)
	if err != nil {
		return err
	}
	deliveries, err := ch.Consume("owlet.events", "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case d, open := <-deliveries:
			if !open {
				return errors.New("broker delivery channel closed")
			}
			if err := handleDelivery(ctx, d, a.processEvent, retry.Publish); err != nil {
				// Terminate the session with this delivery unacked. The broker
				// requeues it and a late confirmation cannot settle a new job.
				return err
			}
		}
	}
}
