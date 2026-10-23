package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPollerValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"valid", func(*Config) {}, ""},
		{"interval", func(c *Config) { c.GitHubPoller.IntervalSeconds = -1 }, "interval_seconds"},
		{"owner", func(c *Config) { r := c.Repos["zino-ci"]; r.Owner = ""; c.Repos["zino-ci"] = r }, "owner"},
		{"provider", func(c *Config) { r := c.Repos["zino-ci"]; r.Provider = "gitea"; c.Repos["zino-ci"] = r }, "provider github"},
		{"glob", func(c *Config) { r := c.Repos["zino-ci"]; r.PollRefs = []string{"feature-*"}; c.Repos["zino-ci"] = r }, "explicit branch"},
		{"disallowed", func(c *Config) { r := c.Repos["zino-ci"]; r.PollRefs = []string{"dev"}; c.Repos["zino-ci"] = r }, "outside allowed_refs"},
		{"duplicate", func(c *Config) {
			r := c.Repos["zino-ci"]
			r.PollRefs = []string{"main", "main"}
			c.Repos["zino-ci"] = r
		}, "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load("../../config.yml")
			if err != nil {
				t.Fatal(err)
			}
			tc.mutate(cfg)
			err = cfg.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestPollerRuntimeReloadKeepsLastGoodTokenAndConfig(t *testing.T) {
	t.Setenv("ZINO_DEPLOY_TOKEN", "test")
	t.Setenv("ZINO_GITHUB_TOKEN", "first")
	cfg, err := Load("../../config.yml")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "config.yml")
	write := func() {
		t.Helper()
		data, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	runtime, err := LoadRuntime(name)
	if err != nil {
		t.Fatal(err)
	}
	before := runtime.Snapshot()
	if before.GitHubToken != "first" {
		t.Fatal("token not loaded")
	}
	t.Setenv("ZINO_GITHUB_TOKEN", "second")
	cfg.GitHubPoller.IntervalSeconds = -1
	write()
	if _, err := runtime.Reload(); err == nil {
		t.Fatal("invalid reload accepted")
	}
	if after := runtime.Snapshot(); after.Config != before.Config || after.GitHubToken != "first" {
		t.Fatal("bad reload replaced last-good snapshot")
	}
	cfg.GitHubPoller.IntervalSeconds = 120
	write()
	after, err := runtime.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if after.GitHubToken != "second" || after.Config.GitHubPoller.IntervalSeconds != 120 {
		t.Fatal("reload did not apply token and interval")
	}
}

func TestCheckedInPollingScope(t *testing.T) {
	cfg, err := Load("../../config.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.GitHubPoller.Enabled {
		t.Fatal("self-deploy polling is disabled")
	}
	expected := map[string][]string{"zino-ci": {"main"}, "obs": {"master"}}
	if cfg.Repos["obs"].PollWorkflow != "" {
		t.Fatal("obs builds on the LAN and must not wait for an Actions image push")
	}
	for key, repo := range cfg.Repos {
		if refs, ok := expected[key]; ok {
			if repo.Owner != "palzino" || !slices.Equal(repo.PollRefs, refs) {
				t.Fatalf("unexpected poll scope for %s: %+v", key, repo)
			}
		} else if len(repo.PollRefs) > 0 {
			t.Fatalf("unexpected polling enabled for %s", key)
		}
	}
}
