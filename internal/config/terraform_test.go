package config

import "testing"

func TestTerraformValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Target, *Checkout)
	}{
		{"missing config", func(t *Target, _ *Checkout) { t.Terraform = nil }},
		{"wrong executor", func(t *Target, _ *Checkout) { t.Executor = "git-compose" }},
		{"unsynced checkout", func(_ *Target, c *Checkout) { c.SyncMode = "none" }},
		{"escaping root", func(t *Target, _ *Checkout) { t.Terraform.Root = ".." }},
		{"absolute root", func(t *Target, _ *Checkout) { t.Terraform.Root = "/root" }},
		{"unpinned image", func(t *Target, _ *Checkout) { t.Terraform.Image = "registry/ci:latest" }},
		{"checked in secrets", func(t *Target, _ *Checkout) { t.Terraform.EnvFile = "/srv/repo/secrets.env" }},
		{"wildcard branch", func(t *Target, _ *Checkout) { t.AllowedRefs = []string{"feature-*"} }},
		{"implicit branch", func(t *Target, _ *Checkout) { t.AllowedRefs = nil }},
		{"multiple branches", func(t *Target, _ *Checkout) { t.AllowedRefs = []string{"main", "dev"} }},
		{"missing state key", func(t *Target, _ *Checkout) { t.Terraform.StateKey = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := Target{Executor: "terraform", AllowedRefs: []string{"main"}, Terraform: &Terraform{Root: "monitoring", Image: "registry/ci@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", EnvFile: "/etc/terraform/env", StateKey: "test"}}
			checkout := Checkout{Cwd: "/srv/repo", SyncMode: "git"}
			if got := validateTerraform("test", target, checkout); len(got) != 0 {
				t.Fatal(got)
			}
			tc.mutate(&target, &checkout)
			if got := validateTerraform("test", target, checkout); len(got) == 0 {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
}
