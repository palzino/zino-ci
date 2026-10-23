package planner

import (
	"slices"
	"testing"
	"zino-ci/internal/config"
)

func TestTerraformTargetsAreScopedToRootAndDeploymentBranch(t *testing.T) {
	cfg, err := config.Load("../../config.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ repo, ref, path, target string }{
		{"obs", "master", "grafana-dashboards/main.tf", "terraform-obs"},
		{"obs", "feature-test", "grafana-dashboards/main.tf", ""},
		{"obs", "main", "grafana-dashboards/main.tf", ""},
		{"obs", "master", "loki/config.yml", "obs-prometheus"},
		{"zino-ci", "main", "monitoring/main.tf", "terraform-zino-ci"},
	} {
		t.Run(tc.repo+"/"+tc.ref+"/"+tc.path, func(t *testing.T) {
			p, err := PlanGiteaPush(cfg, GiteaPushPayload{Repository: GiteaRepository{Name: tc.repo}, Ref: "refs/heads/" + tc.ref, Commits: []GiteaCommit{{Modified: []string{tc.path}}}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.target == "" {
				if slices.Contains(p.Targets, "terraform-obs") || slices.Contains(p.Targets, "terraform-zino-ci") {
					t.Fatal(p.Targets)
				}
			} else if len(p.Targets) != 1 || p.Targets[0] != tc.target {
				t.Fatal(p.Targets)
			}
		})
	}
}
