package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"
	"uuid"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"

	"github.com/creativeyann17/go-docstore"
	fiberauth "github.com/creativeyann17/go-fiber-auth"
	"github.com/yann/mist-drive/api/internal/compress"
	"github.com/yann/mist-drive/api/internal/config"
	"github.com/yann/mist-drive/api/internal/events"
	"github.com/yann/mist-drive/api/internal/features"
	"github.com/yann/mist-drive/api/internal/httpx"
	"github.com/yann/mist-drive/api/internal/logger"
	"github.com/yann/mist-drive/api/internal/notify"
	"github.com/yann/mist-drive/api/internal/quota"
	"github.com/yann/mist-drive/api/internal/s3x"
	"github.com/yann/mist-drive/api/internal/sessions"
	"github.com/yann/mist-drive/api/internal/uploads"
	"github.com/yann/mist-drive/api/internal/users"
	"github.com/yann/mist-drive/api/internal/webui"
)

// Version is overridden at build time via -ldflags "-X main.Version=1.2.3".
// Defaults to "dev" so ad-hoc builds skip the version check.
var Version = "dev"

func main() {
	cfg := config.Load()

	appLog := logger.New(logger.Config{
		ServiceName: cfg.ServiceName,
		LogLevel:    cfg.LogLevel,
		LogPath:     cfg.LogPath,
		SkipPaths:   []string{"/health"},
	})

	// One SQLite database for all document stores (users, uploads,
	// compress queue). WAL mode: safe for this process plus any future
	// CLI/tool reading the same file. Legacy JSON layouts are migrated
	// on first boot by each store (renamed to *.pre-sqlite).
	ds, err := docstore.Open(filepath.Join(cfg.DataDir, "mist.db"))
	if err != nil {
		appLog.Fatal("docstore open: %v", err)
	}
	defer ds.Close()
	// Per-operation debug records (op/collection/id/duration) appear
	// under LOG_LEVEL=DEBUG through the app's own handlers.
	ds.SetLogger(appLog.Slog().With("component", "docstore"))

	userStore, err := users.NewStore(ds, cfg.DataDir)
	if err != nil {
		appLog.Fatal("users store init: %v", err)
	}
	uploadStore, err := uploads.NewStore(ds, cfg.DataDir)
	if err != nil {
		appLog.Fatal("uploads store init: %v", err)
	}
	sessionStore, err := sessions.NewStore(ds)
	if err != nil {
		appLog.Fatal("sessions store init: %v", err)
	}
	s3c, err := s3x.New(cfg.S3Endpoint, cfg.S3AccessKey, cfg.S3SecretKey, cfg.S3UseSSL, cfg.PublicS3Host)
	if err != nil {
		appLog.Fatal("s3 client init: %v", err)
	}

	if err := bootstrapAdmin(cfg, userStore, s3c); err != nil {
		appLog.Fatal("admin bootstrap: %v", err)
	}
	appLog.Info("admin user ready (login=%s)", cfg.AdminLogin)

	reservations := quota.New()
	go gcStaleUploads(cfg, uploadStore, s3c, reservations, appLog.With("component", "upload-gc"))

	eventsHub := events.NewHub()

	// srv is constructed before the compress engine so it can be passed as
	// a ProcessingTracker — the engine marks keys in-progress, the file
	// listing API returns them, and the UI shows ⏳.
	srv := &httpx.Server{
		Cfg: cfg, Users: userStore, S3: s3c,
		Uploads:      uploadStore,
		Sessions:     sessionStore,
		Reservations: reservations,
		Events:       eventsHub,
		Log:          appLog.With("component", "auth"),
		Version:      Version,
		Features:     features.Current(),
		Mailer:       notify.New(*cfg),
	}

	// COMPRESS_WORKERS=0 (default) disables compression entirely — no queue
	// is created and uploads are never enqueued, saving disk and CPU.
	if cfg.CompressWorkers > 0 {
		compressQueue, err := compress.NewQueue(ds, filepath.Join(cfg.DataDir, "compress-queue.json"))
		if err != nil {
			appLog.Fatal("compress queue init: %v", err)
		}
		srv.CompressQueue = compressQueue
		go compress.Start(cfg, compressQueue, s3c, eventsHub, srv, userStore, appLog.With("component", "compress"))
	}

	app := fiber.New(fiber.Config{
		AppName:               "mist-drive",
		DisableStartupMessage: true,
		// Trust X-Forwarded-For set by Traefik so c.IP() returns the real
		// client IP rather than the Traefik container IP.
		ProxyHeader: fiber.HeaderXForwardedFor,
		// Default 4 KiB is too small when a browser accumulates large cookies
		// from other apps on the same localhost origin (e.g. local work devenvs
		// with OIDC session JWTs). 16 KiB covers realistic worst cases.
		ReadBufferSize: 16 * 1024,
	})
	app.Use(recover.New())
	// CORS is intentionally not configured: the SPA is served from the
	// same origin as the API (see webui.Mount below), so cross-origin
	// requests shouldn't reach us in the first place. If you ever need
	// to talk to this API from a different origin, add cors.New() back
	// here with an explicit allowlist — never "*" once auth is real.

	// Request logger (skips configured paths)
	app.Use(func(c *fiber.Ctx) error {
		start := time.Now()
		err := c.Next()
		if !appLog.ShouldSkip(c.Path()) {
			// A returned error is turned into the response by the error
			// handler only after this middleware, so derive its status here.
			status := c.Response().StatusCode()
			if fe := (*fiber.Error)(nil); errors.As(err, &fe) {
				status = fe.Code
			} else if err != nil {
				status = fiber.StatusInternalServerError
			}
			args := []any{
				"method", c.Method(),
				"path", c.Path(),
				"status", status,
				"latency", time.Since(start),
			}
			if uid := httpx.UID(c); uid != "" {
				args = append(args, "uid", uid)
			}
			if client := c.Get("X-Client"); client != "" {
				args = append(args, "client", client)
			}
			appLog.LogAttrs(slog.LevelInfo, "request", args...)
		}
		return err
	})

	srv.Register(app)

	// Embedded SPA — must come AFTER srv.Register so API/auth/ws
	// routes take precedence. Anything that falls through lands on
	// the Vite build baked into the binary via //go:embed.
	if err := webui.Mount(app); err != nil {
		appLog.Fatal("webui mount: %v", err)
	}

	appLog.Info("starting %s on port %s (level=%s)", cfg.ServiceName, cfg.Port, cfg.LogLevel)
	if err := app.Listen(":" + cfg.Port); err != nil {
		appLog.Fatal("listen: %v", err)
	}
}

// bootstrapAdmin ensures the one admin account (from ADMIN_LOGIN /
// ADMIN_PASSWORD) exists, creating it on first boot. If it already
// exists, its password is re-synced to the current ADMIN_PASSWORD on
// every boot — changing the env var and restarting is always enough,
// no manual DB edit ever needed. Only actually writes (and bumps
// TokenVersion, dropping any stale session) when the password differs
// from what's stored, so a normal restart with an unchanged env var
// stays a true no-op.
func bootstrapAdmin(cfg *config.Config, s *users.Store, s3c *s3x.Client) error {
	u, err := s.GetByLogin(cfg.AdminLogin)
	if err != nil {
		hash, err := fiberauth.HashPassword(cfg.AdminPassword)
		if err != nil {
			return fmt.Errorf("hash admin password: %w", err)
		}
		id := uuid.New().String()
		u := &users.User{
			ID: id, Login: cfg.AdminLogin, BcryptPwd: hash,
			QuotaBytes: cfg.DefaultQuota,
			Role:       users.RoleAdmin, CreatedAt: time.Now(),
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s3c.EnsureBucket(ctx, u.Bucket()); err != nil {
			return err
		}
		return s.Create(u)
	}
	if fiberauth.VerifyPassword(u.BcryptPwd, cfg.AdminPassword) {
		return nil
	}
	hash, err := fiberauth.HashPassword(cfg.AdminPassword)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}
	u.BcryptPwd = hash
	u.TokenVersion++
	return s.Update(u)
}

func gcStaleUploads(cfg *config.Config, us *uploads.Store, s3c *s3x.Client, res *quota.Reservations, appLog *logger.Logger) {
	boot := time.Now()
	release := func(st *uploads.State) {
		// Reservations are in memory: older uploads hold none in this process.
		if st.CreatedAt.After(boot) {
			res.Release(st.UserID, st.Size)
		}
	}
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if n := uploads.GC(ctx, us, s3c, cfg.UploadTTL, release); n > 0 {
			appLog.Warn("reclaimed %d stale upload(s)", n)
		}
	}
	run()
	t := time.NewTicker(1 * time.Hour)
	defer t.Stop()
	for range t.C {
		run()
	}
}
