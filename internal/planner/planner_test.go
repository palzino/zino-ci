package planner

import (
	"path/filepath"
	"testing"

	"zino-ci/internal/config"
)

func TestPlanGiteaPushMatchesScopedTargets(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/x-downloader-api/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "x-downloader-api" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
}

func TestPlanGiteaPushReturnsNoTargetsForUnmatchedPaths(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"README.md"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 0 {
		t.Fatalf("expected no matched targets, got %#v", plan.Targets)
	}
}

func TestPlanGiteaPushIgnoresDeploymentProcedureDocs(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/pgsql",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/x-downloader-api/deployment-procecdure.md"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 0 {
		t.Fatalf("expected ignored deployment doc to produce no targets, got %#v", plan.Targets)
	}
}

func TestPlanGiteaPushAllowsWildcardRefs(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/feature-search",
		Repository: GiteaRepository{
			Name: "marketplays",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"docker-compose.yml"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "marketplays" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
}

func TestPlanGiteaPushMatchesObsYamlChangesOnMaster(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/master",
		Repository: GiteaRepository{
			Name: "obs",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"loki/loki-config.yaml"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "obs-prometheus" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
}

func TestPlanGiteaPushRejectsRefOutsideAllowedPatterns(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	_, err = PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/hotfix-search",
		Repository: GiteaRepository{
			Name: "marketplays",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"docker-compose.yml"}},
		},
	})
	if err == nil {
		t.Fatal("expected disallowed ref to return an error")
	}
}
