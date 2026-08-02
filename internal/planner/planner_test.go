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
		Ref: "refs/heads/main",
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

func TestPlanGiteaPushRoutesOnCompleteHookByRef(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	mainPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/on-complete-script/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "completed-download-script" {
		t.Fatalf("unexpected main targets: %#v", mainPlan.Targets)
	}
	if len(mainPlan.RolloutGroups) != 1 || mainPlan.RolloutGroups[0] != "zinohub-main" {
		t.Fatalf("unexpected main rollout groups: %#v", mainPlan.RolloutGroups)
	}

	devPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/dev",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/on-complete-script/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(dev) error = %v", err)
	}
	if len(devPlan.Targets) != 1 || devPlan.Targets[0] != "completed-download-script-dev" {
		t.Fatalf("unexpected dev targets: %#v", devPlan.Targets)
	}
	if len(devPlan.Checkouts) != 1 || devPlan.Checkouts[0] != "zinohub-ubuntu-dev" {
		t.Fatalf("unexpected dev checkouts: %#v", devPlan.Checkouts)
	}
	if len(devPlan.RolloutGroups) != 1 || devPlan.RolloutGroups[0] != "zinohub-dev" {
		t.Fatalf("unexpected dev rollout groups: %#v", devPlan.RolloutGroups)
	}
}

func TestPlanGiteaPushRoutesBrokerAPIByRef(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	mainPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/download-webhook-api/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "broker-api" {
		t.Fatalf("unexpected main targets: %#v", mainPlan.Targets)
	}

	devPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/dev",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/download-webhook-api/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(dev) error = %v", err)
	}
	if len(devPlan.Targets) != 1 || devPlan.Targets[0] != "broker-api-dev" {
		t.Fatalf("unexpected dev targets: %#v", devPlan.Targets)
	}
	if len(devPlan.Checkouts) != 1 || devPlan.Checkouts[0] != "zinohub-ubuntu-dev" {
		t.Fatalf("unexpected dev checkouts: %#v", devPlan.Checkouts)
	}
	if len(devPlan.RolloutGroups) != 1 || devPlan.RolloutGroups[0] != "zinohub-dev" {
		t.Fatalf("unexpected dev rollout groups: %#v", devPlan.RolloutGroups)
	}

	uatPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/uat",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/download-webhook-api/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(uat) error = %v", err)
	}
	if len(uatPlan.Targets) != 1 || uatPlan.Targets[0] != "broker-api-uat" {
		t.Fatalf("unexpected uat targets: %#v", uatPlan.Targets)
	}
	if len(uatPlan.Checkouts) != 1 || uatPlan.Checkouts[0] != "zinohub-ubuntu" {
		t.Fatalf("unexpected uat checkouts: %#v", uatPlan.Checkouts)
	}
	if len(uatPlan.RolloutGroups) != 1 || uatPlan.RolloutGroups[0] != "zinohub-uat" {
		t.Fatalf("unexpected uat rollout groups: %#v", uatPlan.RolloutGroups)
	}
}

func TestPlanGiteaPushRoutesZinohubByRef(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	mainPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"zinohub/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "zinohub" {
		t.Fatalf("unexpected main targets: %#v", mainPlan.Targets)
	}

	uatPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/uat",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"zinohub/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(uat) error = %v", err)
	}
	if len(uatPlan.Targets) != 1 || uatPlan.Targets[0] != "zinohub-uat" {
		t.Fatalf("unexpected uat targets: %#v", uatPlan.Targets)
	}
	if len(uatPlan.Checkouts) != 1 || uatPlan.Checkouts[0] != "zinohub-alpine-uat" {
		t.Fatalf("unexpected uat checkouts: %#v", uatPlan.Checkouts)
	}
	if len(uatPlan.RolloutGroups) != 1 || uatPlan.RolloutGroups[0] != "zinohub-uat" {
		t.Fatalf("unexpected uat rollout groups: %#v", uatPlan.RolloutGroups)
	}

	devPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/dev",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"zinohub/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(dev) error = %v", err)
	}
	if len(devPlan.Targets) != 1 || devPlan.Targets[0] != "zinohub-dev" {
		t.Fatalf("unexpected dev targets: %#v", devPlan.Targets)
	}
	if len(devPlan.Checkouts) != 1 || devPlan.Checkouts[0] != "zinohub-alpine-dev" {
		t.Fatalf("unexpected dev checkouts: %#v", devPlan.Checkouts)
	}
	if len(devPlan.RolloutGroups) != 1 || devPlan.RolloutGroups[0] != "zinohub-dev" {
		t.Fatalf("unexpected dev rollout groups: %#v", devPlan.RolloutGroups)
	}
}

func TestPlanGiteaPushRoutesZinoDownloaderDevRelease(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/dev-release",
		Repository: GiteaRepository{
			Name: "zino-downloader",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"cmd/zino-server/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0] != "zino-downloader-dev" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
	if len(plan.Checkouts) != 1 || plan.Checkouts[0] != "zino-downloader-dev" {
		t.Fatalf("unexpected checkouts: %#v", plan.Checkouts)
	}
	if len(plan.RolloutGroups) != 1 || plan.RolloutGroups[0] != "zino-downloader-dev" {
		t.Fatalf("unexpected rollout groups: %#v", plan.RolloutGroups)
	}
}

func TestPlanGiteaPushRoutesZinoDownloaderUATRelease(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/uat-release",
		Repository: GiteaRepository{
			Name: "zino-downloader",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"cmd/zino-server/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0] != "zino-downloader-uat" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
	if len(plan.Checkouts) != 1 || plan.Checkouts[0] != "zino-downloader-uat" {
		t.Fatalf("unexpected checkouts: %#v", plan.Checkouts)
	}
	if len(plan.RolloutGroups) != 1 || plan.RolloutGroups[0] != "zino-downloader-uat" {
		t.Fatalf("unexpected rollout groups: %#v", plan.RolloutGroups)
	}
}

func TestPlanGiteaPushRoutesZinoDownloaderMainRelease(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main-release",
		Repository: GiteaRepository{
			Name: "zino-downloader",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"cmd/zino-server/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}
	if len(plan.Targets) != 1 || plan.Targets[0] != "main-release" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
	if len(plan.Checkouts) != 1 || plan.Checkouts[0] != "zino-downloader-main" {
		t.Fatalf("unexpected checkouts: %#v", plan.Checkouts)
	}
	if len(plan.RolloutGroups) != 1 || plan.RolloutGroups[0] != "main-release" {
		t.Fatalf("unexpected rollout groups: %#v", plan.RolloutGroups)
	}
}
