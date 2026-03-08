package main

import (
	"flag"
	"log"
	"net/http"
	"path/filepath"

	"zino-ci/internal/api"
	"zino-ci/internal/config"
	"zino-ci/internal/deploy"
	"zino-ci/internal/jobs"
)

func main() {
	configPath := flag.String("config", "config.yml", "path to the runtime config")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	webhookToken, err := cfg.WebhookToken()
	if err != nil {
		log.Fatalf("resolve webhook token: %v", err)
	}

	jobStore, err := jobs.NewStore(filepath.Join(".data", "jobs.json"))
	if err != nil {
		log.Fatalf("create job store: %v", err)
	}

	engine := deploy.NewEngine(cfg, jobStore, deploy.SSHRunner{})

	log.Printf(
		"starting zino-ci on %s with %d hosts, %d repos, %d checkouts, %d targets",
		cfg.Server.ListenAddress,
		len(cfg.Hosts),
		len(cfg.Repos),
		len(cfg.Checkouts),
		len(cfg.Targets),
	)

	server := api.NewServer(cfg, webhookToken, jobStore, engine)
	if err := http.ListenAndServe(cfg.Server.ListenAddress, server.Handler()); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
