// wa-interface: multi-number WhatsApp gateway (whatsmeow) with API keys, webhooks and MCP.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	"wa-interface/internal/app"
	"wa-interface/internal/config"
	"wa-interface/internal/db"
	"wa-interface/internal/events"
	"wa-interface/internal/httpapi"
	"wa-interface/internal/wa"
	"wa-interface/internal/webhook"
)

var version = "dev"

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("config", "err", err)
		os.Exit(1)
	}
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	database, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	defer database.Close()

	wlog := waLog.Stdout("whatsmeow", strings.ToUpper(cfg.WhatsmeowLogLevel), false)
	container := sqlstore.NewWithDB(stdlib.OpenDBFromPool(database.Pool), "postgres", wlog.Sub("store"))
	if err := container.Upgrade(ctx); err != nil {
		log.Error("whatsmeow store upgrade", "err", err)
		os.Exit(1)
	}

	bus := events.NewBus(database, log)
	safeHTTP := webhook.NewSafeClient(cfg.AllowPrivateWebhooks, time.Duration(cfg.WebhookTimeoutSeconds)*time.Second)
	mediaHTTP := webhook.NewSafeClient(cfg.AllowPrivateWebhooks, 2*time.Minute)

	manager := wa.NewManager(wa.Options{DB: database, Bus: bus, Container: container, Log: log, WALog: wlog,
		DeviceName: cfg.DeviceName, HTTP: mediaHTTP, PublicURL: cfg.PublicURL, MaxMediaBytes: cfg.MaxMediaBytes})
	svc := app.New(database, manager, bus, cfg)
	manager.Intercept = svc.InterceptMessage
	if err := svc.BootstrapAdmin(ctx); err != nil {
		log.Error("bootstrap admin", "err", err)
		os.Exit(1)
	}
	if cfg.AdminKey == "" {
		log.Warn("WAI_ADMIN_KEY is not set: no administrator key is available")
	}

	go webhook.NewDispatcher(database, log, safeHTTP, bus.Wake, cfg.WebhookMaxAttempts).Run(ctx)
	go janitor(ctx, database, log, cfg.EventRetentionDays)
	if err := manager.Start(ctx); err != nil {
		log.Error("start whatsapp sessions", "err", err)
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httpapi.New(svc, log, version).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		log.Info("listening", "addr", cfg.Listen, "public_url", cfg.PublicURL, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	manager.Shutdown()
}

func janitor(ctx context.Context, d *db.DB, log *slog.Logger, days int) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := d.PruneAuth(ctx); err != nil {
			if ctx.Err() == nil {
				log.Error("prune accounts", "err", err)
			}
		} else if n > 0 {
			log.Info("removed abandoned accounts", "count", n)
		}
		if days <= 0 {
			// events are kept forever
		} else if n, err := d.PruneEvents(ctx, time.Duration(days)*24*time.Hour); err != nil {
			if ctx.Err() == nil {
				log.Error("prune events", "err", err)
			}
		} else if n > 0 {
			log.Info("pruned old events", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
