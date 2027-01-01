package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type App struct {
	stopping         <-chan struct{}
	cfg              Config
	db               *gorm.DB
	redis            *redis.Client
	runtimeOnce      sync.Once
	runtime          *appRuntime
	core             *coreServices
	objects          *objectStorage
	hasObjectUploads bool
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate-core" {
		apply := len(os.Args) > 2 && os.Args[2] == "apply"
		if err := migrateCore(context.Background(), apply); err != nil {
			log.Fatal(err)
		}
		return
	}
	mode := "api"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	cfg := configFromEnv().defaults()
	if cfg.MySQLDSN == "" {
		log.Fatal("MYSQL_DSN is required")
	}
	if mode == "api" && len(cfg.JWTSecret) < 32 {
		log.Fatal("JWT_SECRET (32+ chars) is required")
	}
	if mode == "worker" && cfg.RabbitURL == "" {
		log.Fatal("RABBITMQ_URL is required for worker")
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "tmp"), 0700); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "media"), 0750); err != nil {
		log.Fatal(err)
	}
	db, err := openDatabase(cfg.MySQLDSN, &gorm.Config{TranslateError: true})
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 && os.Args[1] == "init-core" {
		if err := initializeCoreDatabase(db); err != nil {
			log.Fatal(err)
		}
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
		return
	}
	if mode != "api" && mode != "worker" {
		if err := coreReady(db); err != nil {
			log.Fatal(err)
		}
	}
	objects, err := newObjectStorage(cfg.ObjectStorage)
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) > 1 && runObjectStorageCommand(mode, os.Args[2:], db, cfg, objects) {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "grant-admin" {
		if len(os.Args) != 3 {
			log.Fatal("usage: owlet-video grant-admin USERNAME")
		}
		if err := grantAdmin(db, os.Args[2]); err != nil {
			log.Fatal(err)
		}
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
		fmt.Println("Administrator access granted")
		return
	}
	sqlDB, err := db.DB()
	if err != nil {
		log.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(16)
	// Retain burst connections within the existing 16-connection ceiling.
	// A much smaller idle pool causes repeated authentication/SET NAMES under load.
	sqlDB.SetMaxIdleConns(16)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	sqlDB.SetConnMaxLifetime(30 * time.Minute)
	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB, PoolSize: 8, DialTimeout: cfg.RedisTimeout, ReadTimeout: cfg.RedisTimeout, WriteTimeout: cfg.RedisTimeout, PoolTimeout: cfg.RedisTimeout, MaxRetries: -1, ContextTimeoutEnabled: true})
	app := &App{cfg: cfg, db: db, redis: rdb, objects: objects}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	app.stopping = ctx.Done()
	defer sqlDB.Close()
	defer rdb.Close()
	if mode == "api" || mode == "worker" {
		if err := app.initCore(); err != nil {
			log.Fatal(err)
		}
		if err := startProfiler(ctx, mode); err != nil {
			log.Fatal(err)
		}
	}
	switch mode {
	case "api":
		server := &http.Server{Addr: cfg.Addr, Handler: app.router(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
		log.Printf("API listening on %s", cfg.Addr)
		if err := serveHTTP(ctx, server); err != nil {
			log.Fatal(err)
		}
	case "worker":
		if err := app.coreWorker(ctx); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
	case "invite":
		code := strings.ReplaceAll(uuid.NewString(), "-", "")
		invite := Invite{CodeHash: shaHex(code), ExpiresAt: time.Now().Add(14 * 24 * time.Hour)}
		if err := db.Create(&invite).Error; err != nil {
			log.Fatal(err)
		}
		fmt.Printf("One-time invite (expires %s): %s\n", invite.ExpiresAt.Format(time.RFC3339), code)
	case "cleanup":
		if err := app.cleanupUploads(); err != nil {
			log.Fatal(err)
		}
		if app.objects != nil {
			if err := app.cleanupObjectUploads(ctx); err != nil {
				log.Fatal(err)
			}
		}
	default:
		log.Fatal("mode must be api, worker, invite, or cleanup")
	}
}

// Wait for in-flight handlers before main tears down Redis and MySQL. In
// particular ListenAndServe returns as soon as Shutdown closes the listener.
func serveHTTP(ctx context.Context, server *http.Server) error {
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func shaHex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
