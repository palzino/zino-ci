package main

import (
	"flag"
	"fmt"
	"log"

	"zino-ci/internal/config"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the runtime config")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	fmt.Printf(
		"config valid: hosts=%d repos=%d checkouts=%d targets=%d rollout_groups=%d\n",
		len(cfg.Hosts),
		len(cfg.Repos),
		len(cfg.Checkouts),
		len(cfg.Targets),
		len(cfg.RolloutGroups),
	)
}
