package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/Esteth/bloominology/internal/config"
	"github.com/Esteth/bloominology/internal/rotation"
	"github.com/Esteth/bloominology/internal/server"
	"github.com/Esteth/bloominology/internal/sources"
)

func main() {
	cfg := config.Load()

	_ = os.MkdirAll(cfg.DataDir, 0o755)
	_ = os.MkdirAll(cfg.PublishedDir(), 0o755)
	_ = os.MkdirAll(cfg.LocalPhotosDir, 0o755)

	pool := sources.NewPool(cfg)
	rot := rotation.NewManager(cfg)
	srv := server.New(cfg, pool, rot)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.SynologyEnabled {
		go func() {
			interval := time.Duration(max(1, cfg.SynologySyncIntervalMinutes)) * time.Minute
			pool.SyncSynology(ctx)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					pool.SyncSynology(ctx)
				}
			}
		}()
	}

	httpServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("Bloominology listening on :%d (frame=%dx%d, schedule=%s %s)",
			cfg.Port, cfg.FrameWidth, cfg.FrameHeight, cfg.ScheduleTimes, cfg.TZ)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("Shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}
