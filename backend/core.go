package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"

	embedding "github.com/ZoeySigel/owlet-video/backend/internal/application/embedding"
	exposure "github.com/ZoeySigel/owlet-video/backend/internal/application/exposure"
	feed "github.com/ZoeySigel/owlet-video/backend/internal/application/feed"
	interaction "github.com/ZoeySigel/owlet-video/backend/internal/application/interaction"
	message "github.com/ZoeySigel/owlet-video/backend/internal/application/message"
	playback "github.com/ZoeySigel/owlet-video/backend/internal/application/playback"
	recommendation "github.com/ZoeySigel/owlet-video/backend/internal/application/recommendation"
	relation "github.com/ZoeySigel/owlet-video/backend/internal/application/relation"
	video "github.com/ZoeySigel/owlet-video/backend/internal/application/video"
	cache "github.com/ZoeySigel/owlet-video/backend/internal/infra/cache"
	metrics "github.com/ZoeySigel/owlet-video/backend/internal/infra/metrics"
	mq "github.com/ZoeySigel/owlet-video/backend/internal/infra/mq"
	accountrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/account"
	embedrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/embedding"
	exposurerepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/exposure"
	feedrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/feed"
	interactionrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/interaction"
	messagerepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/message"
	playbackrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/playback"
	recommendationrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/recommendation"
	relationrepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/relation"
	videorepo "github.com/ZoeySigel/owlet-video/backend/internal/infra/persistence/video"
)

type coreServices struct {
	feed        *feed.Service
	interaction *interaction.Service
	relation    *relation.Service
	message     *message.Service
	video       *video.Service
	exposure    *exposure.Service
	playback    *playback.Service
	cache       *cache.FeedCache
	mq          *mq.RabbitMQ
}

func (a *App) initCore() error {
	if err := coreReady(a.db); err != nil {
		return err
	}
	// Older, local-only installations have no object tables. Keep counting
	// outstanding reservations even when direct upload is switched off.
	if err := a.db.Raw("SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='object_uploads')").Row().Scan(&a.hasObjectUploads); err != nil {
		return err
	}
	if a.objects != nil {
		if err := checkObjectSchema(a.db); err != nil {
			return err
		}
	}
	fc := cache.NewFeedCache(a.redis)
	fr := feedrepo.New(a.db)
	c := &coreServices{cache: fc}
	c.message = message.New(messagerepo.New(a.db)).WithChangeSignal(a.signalNotification)
	writer := c.message
	c.interaction = interaction.New(interactionrepo.New(a.db), interaction.WithHotScoreRecorder(fc), interaction.WithStatCache(fc), interaction.WithMessageWriter(writer))
	c.relation = relation.New(relationrepo.New(a.db), relation.WithMessageWriter(writer), relation.WithFollowFeedBackfiller(followIndex{fr, fc}))
	c.feed = feed.New(fr, feed.WithRecommender(recommendation.New(recommendationrepo.New(a.db))), feed.WithFeedCache(fc))
	c.video = video.New(videorepo.New(a.db))
	// Recommendation reads durable view events directly. The upstream optional
	// event publisher has no profile consumer in this deployment; leave it off
	// rather than accumulate an unconsumed queue indefinitely.
	c.exposure = exposure.New(exposurerepo.New(a.db))
	c.playback = playback.New(playbackrepo.New(a.db))
	a.core = c
	return nil
}

// Embedding the two narrow providers avoids routing application calls through HTTP.
type followIndex struct {
	*feedrepo.Repository
	*cache.FeedCache
}

func (a *App) coreWorker(parent context.Context) error {
	broker, err := mq.NewRabbitMQ(mq.Config{URL: a.cfg.RabbitURL})
	if err != nil {
		return fmt.Errorf("initialize worker broker: %w", err)
	}
	defer broker.Close()
	// The HTTP process only writes the outbox. Give the worker its own services
	// so starting it alongside an HTTP test cannot mutate request dependencies.
	services := *a.core
	services.mq = broker
	worker := &App{cfg: a.cfg, db: a.db, redis: a.redis, core: &services}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	go func() {
		select {
		case <-ctx.Done():
		case <-broker.Done():
			cancel(errors.New("worker broker disconnected"))
		}
	}()
	if a.objects != nil {
		done := make(chan struct{})
		go func() { defer close(done); a.runObjectUploadWorker(ctx) }()
		defer func() { cancel(nil); <-done }()
	}
	if err := worker.consume(ctx); err != nil {
		return err
	}
	if parent.Err() == nil {
		return context.Cause(ctx)
	}
	return nil
}

func (a *App) consume(ctx context.Context) error {
	if err := interaction.NewActionWorker(interactionrepo.New(a.db), a.core.mq).Start(ctx); err != nil {
		return err
	}
	fr := feedrepo.New(a.db)
	if err := video.NewFanoutWorker(fr, a.core.mq, a.core.cache, video.NewFeedPreheater(fr, a.core.cache)).Start(ctx); err != nil {
		return err
	}
	if err := embedding.NewVideoEmbeddingWorker(embedding.New(embedrepo.New(a.db), nil), a.core.mq).Start(ctx); err != nil {
		return err
	}
	go func() {
		if err := metrics.RunServer(ctx, "127.0.0.1:9091"); err != nil {
			log.Printf("worker metrics: %v", err)
		}
	}()
	// The extension outbox reliably relays uploaded video publication to GCFeed.
	return a.runWorker(ctx)
}

func (a *App) createCoreUser(tx *gorm.DB, u *User) error {
	m := accountrepo.UserModel{Account: u.Username, Nickname: u.Username, Password: u.PasswordHash, Bio: u.Bio, AvatarURL: u.AvatarURL, Status: 1, Role: "user"}
	if err := tx.Create(&m).Error; err != nil {
		return err
	}
	u.ID = uint(m.ID)
	u.CreatedAt = m.CreatedAt
	return nil
}

func (a *App) createCoreVideo(tx *gorm.DB, v *Video, key *string) error {
	m := videorepo.VideoModel{
		AuthorID: int64(v.UserID), Title: v.Title, Description: v.Description,
		MediaURL: mediaURL(v.FilePath), CoverURL: mediaURL(v.CoverPath),
		FilePath: v.FilePath, CoverPath: v.CoverPath, Size: v.Size,
		Status: 2, PublishedAt: &v.PublishedAt, IdempotencyKey: key,
	}
	if err := videorepo.InsertVideo(tx, &m); err != nil {
		return err
	}
	v.ID = uint(m.ID)
	v.CreatedAt = m.CreatedAt
	return tx.Create(&videorepo.VideoStatModel{VideoID: m.ID}).Error
}

func (a *App) publishCoreVideo(ctx context.Context, v Video) error {
	e := &video.PublishedEvent{EventID: fmt.Sprintf("owlet-video:%d", v.ID), VideoID: int64(v.ID), AuthorID: int64(v.UserID), Title: v.Title, Description: v.Description, MediaURL: mediaURL(v.FilePath), CoverURL: mediaURL(v.CoverPath), PublishedAt: v.PublishedAt, OccurredAt: time.Now()}
	return a.core.mq.PublishVideoPublished(ctx, e)
}
