package planner

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"zino-ci/internal/config"
)

func TestPlanGiteaPushMatchesScopedTargets(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main-release",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"zinohub/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "zinohub" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
}

// ZDX-53: the legacy x-downloader-api (OpenRC service download-api-go) was
// replaced by the direct-download agent inside zino-server. A push that only
// touches its old source tree must never plan, build, stop or restart it, and
// must not disturb routing of the live ZinoHub, broker and downloader targets.
func TestPlanGiteaPushRetiredXDownloaderAPISelectsNothing(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	for name, target := range cfg.Targets {
		if name == "x-downloader-api" || target.Service == "download-api-go" {
			t.Errorf("retired x-downloader-api target is configured again: %q (service %q)", name, target.Service)
		}
	}
	for name, group := range cfg.RolloutGroups {
		for _, target := range group.Targets {
			if target == "x-downloader-api" {
				t.Errorf("rollout group %q still lists retired target x-downloader-api", name)
			}
		}
	}

	cases := []struct {
		name     string
		repo     string
		modified []string
		want     []string
	}{
		{
			name:     "legacy-only change selects nothing",
			repo:     "ZinoHub",
			modified: []string{"stack/downloading/x-downloader-api/main.go"},
			want:     nil,
		},
		{
			name:     "legacy plus zinohub change selects only zinohub",
			repo:     "ZinoHub",
			modified: []string{"stack/downloading/x-downloader-api/main.go", "zinohub/main.go"},
			want:     []string{"zinohub"},
		},
		{
			name:     "broker change still selects broker-api",
			repo:     "ZinoHub",
			modified: []string{"stack/downloading/download-webhook-api/main.go"},
			want:     []string{"broker-api"},
		},
		{
			name:     "downloader change still selects zino-server release",
			repo:     "zino-downloader",
			modified: []string{"internal/directdownload/agent.go"},
			want:     []string{"main-release"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
				Ref:        "refs/heads/main-release",
				Repository: GiteaRepository{Name: tc.repo},
				Commits:    []GiteaCommit{{Modified: tc.modified}},
			})
			if err != nil {
				t.Fatalf("PlanGiteaPush() error = %v", err)
			}
			if len(plan.Targets) != len(tc.want) {
				t.Fatalf("targets = %#v, want %#v", plan.Targets, tc.want)
			}
			for i := range tc.want {
				if plan.Targets[i] != tc.want[i] {
					t.Fatalf("targets = %#v, want %#v", plan.Targets, tc.want)
				}
			}
		})
	}
}

func TestPlanGiteaPushReturnsNoTargetsForUnmatchedPaths(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main-release",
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

func TestPlanGiteaPushIgnoresMarkdownUpdatesAndMoves(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	cases := []struct {
		name   string
		commit GiteaCommit
	}{
		{
			name:   "modified nested markdown",
			commit: GiteaCommit{Modified: []string{"stack/downloading/download-webhook-api/deployment-procedure.md"}},
		},
		{
			name:   "modified deep zinohub markdown",
			commit: GiteaCommit{Modified: []string{"zinohub/docs/notes.md"}},
		},
		{
			name: "moved markdown",
			commit: GiteaCommit{
				Removed: []string{"zinohub/old-notes.md"},
				Added:   []string{"zinohub/docs/new-notes.md"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := PlanGiteaPush(cfg, GiteaPushPayload{
				Ref: "refs/heads/main-release",
				Repository: GiteaRepository{
					Name: "ZinoHub",
				},
				Commits: []GiteaCommit{tc.commit},
			})
			if err != nil {
				t.Fatalf("PlanGiteaPush() error = %v", err)
			}
			if len(plan.Targets) != 0 {
				t.Fatalf("expected markdown-only changes to produce no targets, got %#v", plan.Targets)
			}
		})
	}
}

func TestMatchPatternDoubleStar(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{pattern: "**/*.md", path: "README.md", want: true},
		{pattern: "**/*.md", path: "zinohub/foo.md", want: true},
		{pattern: "**/*.md", path: "zinohub/docs/notes.md", want: true},
		{pattern: "**/*.md", path: "zinohub/main.go", want: false},
		{pattern: "zinohub/**/*.md", path: "zinohub/docs/notes.md", want: true},
		{pattern: "zinohub/**/*.md", path: "stack/foo.md", want: false},
		{pattern: "zinohub/**", path: "zinohub/main.go", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.pattern+"_"+tc.path, func(t *testing.T) {
			if got := matchPattern(tc.pattern, tc.path); got != tc.want {
				t.Fatalf("matchPattern(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
			}
		})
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
			Name: "obs",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"docker-compose.yml"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "obs-prometheus" {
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

func TestPlanGiteaPushMatchesObsTelegramAgentOnMaster(t *testing.T) {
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
			{Modified: []string{"telegram-agent/src/foo.ts"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 1 || plan.Targets[0] != "obs-prometheus" {
		t.Fatalf("unexpected targets: %#v", plan.Targets)
	}
}

func TestPlanGiteaPushIgnoresObsTelegramAgentMarkdown(t *testing.T) {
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
			{Modified: []string{"telegram-agent/README.md"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush() error = %v", err)
	}

	if len(plan.Targets) != 0 {
		t.Fatalf("expected markdown-only telegram-agent changes to produce no targets, got %#v", plan.Targets)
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
			Name: "obs",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"docker-compose.yml"}},
		},
	})
	if err == nil {
		t.Fatal("expected disallowed ref to return an error")
	}
}

// Rejection classification drives dashboard visibility: expected branch gating
// may be hidden, everything else must stay visible. The gating message phrase
// is load-bearing — migration 000003 backfills historic rows with it and
// jobs.RejectionKind falls back to it for legacy rows — so it is pinned here.
func TestRejectionSentinelsAndKinds(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	t.Run("ref outside allowed patterns is expected gating", func(t *testing.T) {
		_, err := PlanGiteaPush(cfg, GiteaPushPayload{
			Ref:        "refs/heads/hotfix-search",
			Repository: GiteaRepository{Name: "obs"},
			Commits:    []GiteaCommit{{Modified: []string{"docker-compose.yml"}}},
		})
		if err == nil {
			t.Fatal("expected rejection")
		}
		if !errors.Is(err, ErrRefNotAllowed) {
			t.Fatalf("expected ErrRefNotAllowed, got %v", err)
		}
		if got := RejectionKindOf(err); got != RejectionExpectedGating {
			t.Fatalf("RejectionKindOf() = %q, want %q", got, RejectionExpectedGating)
		}
		if !strings.Contains(err.Error(), "is not allowed for repo") {
			t.Fatalf("gating message lost its stable phrase: %q", err.Error())
		}
	})

	t.Run("unconfigured repo stays unexpected", func(t *testing.T) {
		_, err := PlanGiteaPush(cfg, GiteaPushPayload{
			Ref:        "refs/heads/main",
			Repository: GiteaRepository{Name: "not-a-configured-repo"},
			Commits:    []GiteaCommit{{Modified: []string{"docker-compose.yml"}}},
		})
		if err == nil {
			t.Fatal("expected rejection")
		}
		if !errors.Is(err, ErrRepoNotConfigured) {
			t.Fatalf("expected ErrRepoNotConfigured, got %v", err)
		}
		if errors.Is(err, ErrRefNotNormalizable) {
			t.Fatal("repo rejection must not match the invalid-ref sentinel")
		}
		if got := RejectionKindOf(err); got != RejectionUnexpected {
			t.Fatalf("RejectionKindOf() = %q, want %q", got, RejectionUnexpected)
		}
	})

	t.Run("unnormalizable ref stays unexpected", func(t *testing.T) {
		_, err := PlanGiteaPush(cfg, GiteaPushPayload{
			Ref:        "   ",
			Repository: GiteaRepository{Name: "obs"},
		})
		if err == nil {
			t.Fatal("expected rejection")
		}
		if !errors.Is(err, ErrRefNotNormalizable) {
			t.Fatalf("expected ErrRefNotNormalizable, got %v", err)
		}
		if errors.Is(err, ErrRepoNotConfigured) {
			t.Fatal("invalid-ref rejection must not match the repo sentinel")
		}
		if got := RejectionKindOf(err); got != RejectionUnexpected {
			t.Fatalf("RejectionKindOf() = %q, want %q", got, RejectionUnexpected)
		}
	})

	t.Run("unknown errors classify as unexpected", func(t *testing.T) {
		if got := RejectionKindOf(errors.New("boom")); got != RejectionUnexpected {
			t.Fatalf("RejectionKindOf() = %q, want %q", got, RejectionUnexpected)
		}
	})

	t.Run("wrapped sentinel still classifies", func(t *testing.T) {
		wrapped := fmt.Errorf("plan: %w", ErrRefNotAllowed)
		if got := RejectionKindOf(wrapped); got != RejectionExpectedGating {
			t.Fatalf("RejectionKindOf() = %q, want %q", got, RejectionExpectedGating)
		}
		if !errors.Is(wrapped, ErrRefNotAllowed) {
			t.Fatal("errors.Is lost the wrapped sentinel")
		}
	})
}

func TestPlanGiteaPushRoutesOnCompleteHookByRef(t *testing.T) {
	cfg, err := config.Load(filepath.Join("..", "..", "config.yml"))
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	mainPlan, err := PlanGiteaPush(cfg, GiteaPushPayload{
		Ref: "refs/heads/main-release",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/on-complete-script/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main-release) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "completed-download-script" {
		t.Fatalf("unexpected main-release targets: %#v", mainPlan.Targets)
	}
	if len(mainPlan.RolloutGroups) != 1 || mainPlan.RolloutGroups[0] != "zinohub-main" {
		t.Fatalf("unexpected main-release rollout groups: %#v", mainPlan.RolloutGroups)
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
		Ref: "refs/heads/main-release",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"stack/downloading/download-webhook-api/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main-release) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "broker-api" {
		t.Fatalf("unexpected main-release targets: %#v", mainPlan.Targets)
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
		Ref: "refs/heads/main-release",
		Repository: GiteaRepository{
			Name: "ZinoHub",
		},
		Commits: []GiteaCommit{
			{Modified: []string{"zinohub/main.go"}},
		},
	})
	if err != nil {
		t.Fatalf("PlanGiteaPush(main-release) error = %v", err)
	}
	if len(mainPlan.Targets) != 1 || mainPlan.Targets[0] != "zinohub" {
		t.Fatalf("unexpected main-release targets: %#v", mainPlan.Targets)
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
