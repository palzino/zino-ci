package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"zino-ci/internal/api"
	"zino-ci/internal/config"
	"zino-ci/internal/deploy"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/mcpserver"
	"zino-ci/internal/observability"
	"zino-ci/internal/poller"
)

func main() {
	configPath := flag.String("config", "config.yml", "path to the runtime config")
	flag.Parse()

	runtimeCfg, err := config.LoadRuntime(*configPath)
	if err != nil {
		log.Fatalf("load runtime config: %v", err)
	}
	snapshot := runtimeCfg.Snapshot()

	obs := snapshot.Config.Observability
	if err := observability.InitOTel(obs.ServiceName, obs.ServiceVersion, obs.Environment, obs.CollectorEndpoint(), obs.TraceSampleRate); err != nil {
		log.Fatalf("initialize OpenTelemetry: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := observability.ShutdownOTel(ctx); err != nil {
			log.Printf("shutdown OpenTelemetry: %v", err)
		}
	}()

	if slogLogger, err := observability.InitLogger(obs.ServiceName, obs.ServiceVersion, obs.Environment, obs.CollectorEndpoint()); err != nil {
		log.Fatalf("initialize OTel logger: %v", err)
	} else {
		logger.SetDefault(slogLogger)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := observability.ShutdownLogger(ctx); err != nil {
			log.Printf("shutdown logger: %v", err)
		}
	}()

	// NewStore applies its own migrate/open vs import/reclaim budgets.
	jobStore, err := jobs.NewStore(context.Background(), snapshot.Config.Database.URL)
	if err != nil {
		log.Fatalf("create job store: %v", err)
	}
	defer func() {
		if err := jobStore.Close(); err != nil {
			log.Printf("close job store: %v", err)
		}
	}()

	engine := deploy.NewEngine(runtimeCfg, jobStore, deploy.SSHRunner{})
	// Stop outbound polling before the store and telemetry providers close.
	pollCtx, stopPolling := context.WithCancel(context.Background())
	var pollWG sync.WaitGroup
	gitPoller := poller.New(runtimeCfg, jobStore, engine, nil)
	pollWG.Go(func() {
		gitPoller.Run(pollCtx)
	})
	defer func() {
		stopPolling()
		pollWG.Wait()
	}()

	mcpHandler := mcpserver.Handler(mcpserver.New(jobStore, obs.ServiceVersion, logger.Log))

	log.Printf(
		"starting zino-ci on %s with %d hosts, %d repos, %d checkouts, %d targets",
		snapshot.Config.Server.ListenAddress,
		len(snapshot.Config.Hosts),
		len(snapshot.Config.Repos),
		len(snapshot.Config.Checkouts),
		len(snapshot.Config.Targets),
	)

	server := api.NewServer(runtimeCfg, jobStore, engine, mcpHandler, gitPoller)
	handler := otelhttp.NewHandler(
		server.Handler(),
		"zino-ci.http",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			// Go 1.22+ patterns already include the method ("GET /api/poller");
			// prefixing r.Method again made Tempo show "GET GET /api/poller".
			if r.Pattern != "" {
				return r.Pattern
			}
			return r.Method + " " + r.URL.Path
		}),
	)

	httpServer := &http.Server{
		Addr:              snapshot.Config.Server.ListenAddress,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- httpServer.ListenAndServe()
	}()

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-sigCtx.Done():
		log.Printf("shutdown signal received")
		stopPolling()
		pollWG.Wait()
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("serve: %v", err)
		}
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
	log.Printf("shutdown complete")
}
