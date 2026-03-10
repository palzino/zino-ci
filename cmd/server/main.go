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

	runtimeCfg, err := config.LoadRuntime(*configPath)
	if err != nil {
		log.Fatalf("load runtime config: %v", err)
	}

	jobStore, err := jobs.NewStore(filepath.Join(".data", "jobs.json"))
	if err != nil {
		log.Fatalf("create job store: %v", err)
	}

	engine := deploy.NewEngine(runtimeCfg, jobStore, deploy.SSHRunner{})
	snapshot := runtimeCfg.Snapshot()

	log.Printf(
		"starting zino-ci on %s with %d hosts, %d repos, %d checkouts, %d targets",
		snapshot.Config.Server.ListenAddress,
		len(snapshot.Config.Hosts),
		len(snapshot.Config.Repos),
		len(snapshot.Config.Checkouts),
		len(snapshot.Config.Targets),
	)

	server := api.NewServer(runtimeCfg, jobStore, engine)
	if err := http.ListenAndServe(snapshot.Config.Server.ListenAddress, server.Handler()); err != nil {
		log.Fatalf("serve: %v", err)
	}
}
