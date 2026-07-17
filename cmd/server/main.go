package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"zino-ci/internal/api"
	"zino-ci/internal/config"
	"zino-ci/internal/deploy"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/observability"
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

	jobStore, err := jobs.NewStore(filepath.Join(".data", "jobs.json"))
	if err != nil {
		log.Fatalf("create job store: %v", err)
	}

	engine := deploy.NewEngine(runtimeCfg, jobStore, deploy.SSHRunner{})

	log.Printf(
		"starting zino-ci on %s with %d hosts, %d repos, %d checkouts, %d targets",
		snapshot.Config.Server.ListenAddress,
		len(snapshot.Config.Hosts),
		len(snapshot.Config.Repos),
		len(snapshot.Config.Checkouts),
		len(snapshot.Config.Targets),
	)

	server := api.NewServer(runtimeCfg, jobStore, engine)
	handler := otelhttp.NewHandler(
		server.Handler(),
		"zino-ci.http",
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			if r.Pattern != "" {
				return r.Method + " " + r.Pattern
			}
			return r.Method + " " + r.URL.Path
		}),
	)
	if err := http.ListenAndServe(snapshot.Config.Server.ListenAddress, handler); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
