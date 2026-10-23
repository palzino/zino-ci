package config

import "testing"

func TestImageBuildValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Target, *Checkout)
	}{
		{"wrong executor", func(t *Target, _ *Checkout) { t.Executor = "docker-compose" }},
		{"unsynced checkout", func(_ *Target, c *Checkout) { c.SyncMode = "none" }},
		{"unapproved service", func(t *Target, _ *Checkout) { t.ImageBuilds[0].Service = "unapproved" }},
		{"duplicate service", func(t *Target, _ *Checkout) { t.ImageBuilds = append(t.ImageBuilds, t.ImageBuilds[0]) }},
		{"context escape", func(t *Target, _ *Checkout) { t.ImageBuilds[0].Context = "../secret" }},
		{"absolute context", func(t *Target, _ *Checkout) { t.ImageBuilds[0].Context = "/root" }},
		{"tagged image", func(t *Target, _ *Checkout) { t.ImageBuilds[0].Image += ":latest" }},
		{"invalid platform", func(t *Target, _ *Checkout) { t.ImageBuilds[0].Platform = "amd64; command" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := Target{Executor: "git-compose", AllowedServices: []string{"agent"}, ImageBuilds: []ImageBuild{{Service: "agent", Context: "telegram-agent", Image: "registry.lan:3000/team/agent", Platform: "linux/amd64"}}}
			checkout := Checkout{SyncMode: "git"}
			if got := validateImageBuilds("test", target, checkout); len(got) != 0 {
				t.Fatalf("valid build rejected: %v", got)
			}
			tc.mutate(&target, &checkout)
			if got := validateImageBuilds("test", target, checkout); len(got) == 0 {
				t.Fatal("invalid image build accepted")
			}
		})
	}
}

func TestOBSBuildsOnLAN(t *testing.T) {
	cfg, err := Load("../../config.yml")
	if err != nil {
		t.Fatal(err)
	}
	builds := cfg.Targets["obs-prometheus"].ImageBuilds
	if len(builds) != 1 || builds[0].Service != "telegram-agent" || builds[0].Context != "telegram-agent" || builds[0].Image != "gitea.palvir.dev/palzino/obs" || builds[0].Platform != "linux/amd64" {
		t.Fatalf("unexpected OBS image builds: %+v", builds)
	}
	if cfg.Repos["obs"].PollWorkflow != "" {
		t.Fatal("OBS still depends on Actions publishing to the LAN registry")
	}
}
