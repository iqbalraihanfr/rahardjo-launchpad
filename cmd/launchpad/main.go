package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"rahardjo.dev/launchpad/internal/ai"
	"rahardjo.dev/launchpad/internal/config"
	"rahardjo.dev/launchpad/internal/runner"
	"rahardjo.dev/launchpad/internal/server"
	"rahardjo.dev/launchpad/internal/store"
)

func main() {
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("configuration guard failed: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := connectWithRetry(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("postgres connection failed: %v", err)
	}
	defer pool.Close()

	st := store.New(pool)
	if err := st.Migrate(ctx); err != nil {
		log.Fatalf("database migration failed: %v", err)
	}

	var podRunner runner.Runner = runner.NewSimulated()
	switch {
	case cfg.LocalDocker:
		podRunner = runner.NewLocalDocker()
	case cfg.HasRemoteRunner():
		podRunner = runner.NewRemote(runner.RemoteConfig{
			BaseURL:              cfg.RemoteRunnerURL,
			Secret:               cfg.RemoteRunnerSecret,
			CFAccessClientID:     cfg.RemoteRunnerCFAccessID,
			CFAccessClientSecret: cfg.RemoteRunnerCFAccessSecret,
		})
	}

	var aiUpstream ai.Upstream = &ai.MockUpstream{AllowSimulatedFailure: cfg.AllowSandboxSimulator}
	if cfg.HasLiveAIUpstream() {
		aiUpstream = &ai.OpenAIUpstream{
			BaseURL:                cfg.AIUpstreamURL,
			APIKey:                 cfg.AIUpstreamKey,
			DefaultReasoningEffort: cfg.EffectiveReasoningEffort(),
			FallbackModels:         cfg.AIUpstreamFallbackModels,
		}
	}

	appSrv := server.New(cfg, st, podRunner, aiUpstream)
	defer appSrv.Close()

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           appSrv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("Rahardjo Launchpad listening on :%s (env=%s runner=%s ai=%s origin=%s)",
			cfg.Port, cfg.AppEnv, podRunner.Mode(), aiUpstream.Name(), cfg.AppOrigin)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("shutting down cleanly...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}

func connectWithRetry(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	var lastErr error
	for attempt := 1; attempt <= 10; attempt++ {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		pool, err := pgxpool.New(cctx, dsn)
		if err == nil {
			if pingErr := pool.Ping(cctx); pingErr == nil {
				cancel()
				return pool, nil
			} else {
				lastErr = pingErr
				pool.Close()
			}
		} else {
			lastErr = err
		}
		cancel()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil, lastErr
}
