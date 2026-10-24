package planner

import (
	"reflect"
	"testing"
	"zino-ci/internal/config"
)

func TestPlanRetryValidatesCurrentScope(t *testing.T) {
	for _, scenario := range []string{"valid", "removed repo", "branch excluded", "target branch excluded", "removed target", "target moved repo", "no targets"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := &config.Config{
				Repos:         map[string]config.Repo{"app": {Name: "App", AllowedRefs: []string{"release/*"}}},
				Checkouts:     map[string]config.Checkout{"new-checkout": {Repo: "app"}},
				Targets:       map[string]config.Target{"api": {Checkout: "new-checkout", AllowedRefs: []string{"release/*"}}, "new-target": {Checkout: "new-checkout"}},
				RolloutGroups: map[string]config.RolloutGroup{"current-group": {Repo: "app", Ref: "release/v1", Targets: []string{"api"}}},
			}
			original := Plan{RepoName: "App", Ref: "release/v1", After: "abc", Targets: []string{"api"}, Checkouts: []string{"old-checkout"}, RolloutGroups: []string{"old-group"}}
			switch scenario {
			case "removed repo":
				delete(cfg.Repos, "app")
			case "branch excluded":
				r := cfg.Repos["app"]
				r.AllowedRefs = []string{"main"}
				cfg.Repos["app"] = r
			case "target branch excluded":
				v := cfg.Targets["api"]
				v.AllowedRefs = []string{"main"}
				cfg.Targets["api"] = v
			case "removed target":
				delete(cfg.Targets, "api")
			case "target moved repo":
				cfg.Checkouts["new-checkout"] = config.Checkout{Repo: "another-app"}
			case "no targets":
				original.Targets = nil
			}
			plan, err := PlanRetry(cfg, original)
			if scenario != "valid" {
				if err == nil {
					t.Fatal("invalid scope accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !plan.Retry || !reflect.DeepEqual(plan.Targets, []string{"api"}) || !reflect.DeepEqual(plan.Checkouts, []string{"new-checkout"}) || !reflect.DeepEqual(plan.RolloutGroups, []string{"current-group"}) || plan.After != original.After || plan.Ref != original.Ref {
				t.Fatalf("incorrect plan: %+v", plan)
			}
		})
	}
}
