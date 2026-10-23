package config

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Terraform is a single approved root using existing host-side credentials.
// Apply defaults to false so a newly configured target only produces a plan.
type Terraform struct {
	Root     string `yaml:"root"`
	Image    string `yaml:"image"`
	EnvFile  string `yaml:"env_file"`
	StateKey string `yaml:"state_key"`
	Apply    bool   `yaml:"apply"`
}

var terraformStateKeyRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
var terraformDigestRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.:/_-]*@sha256:[0-9a-f]{64}$`)

func validateTerraform(name string, target Target, checkout Checkout) []string {
	if target.Executor != "terraform" && target.Terraform == nil {
		return nil
	}
	prefix := "targets." + name + ".terraform"
	var problems []string
	if target.Executor != "terraform" || target.Terraform == nil {
		return []string{prefix + " requires the terraform executor and configuration"}
	}
	tf := target.Terraform
	if !checkout.RequiresSync() || !path.IsAbs(checkout.Cwd) || strings.ContainsAny(checkout.Cwd, ":,\n\r\x00") {
		problems = append(problems, prefix+" requires a synced absolute checkout")
	}
	if tf.Root == "" || tf.Root == "." || tf.Root == ".." || path.IsAbs(tf.Root) || path.Clean(tf.Root) != tf.Root || strings.HasPrefix(tf.Root, "../") || strings.ContainsAny(tf.Root, "\\\n\r\x00:,") {
		problems = append(problems, prefix+".root must be a subdirectory inside the checkout")
	}
	if !terraformDigestRE.MatchString(tf.Image) {
		problems = append(problems, prefix+".image must be pinned by sha256 digest")
	}
	if !path.IsAbs(tf.EnvFile) || path.Clean(tf.EnvFile) != tf.EnvFile || strings.ContainsAny(tf.EnvFile, "\\\n\r\x00") || tf.EnvFile == checkout.Cwd || strings.HasPrefix(tf.EnvFile, strings.TrimSuffix(checkout.Cwd, "/")+"/") {
		problems = append(problems, prefix+".env_file must be an absolute path outside the checkout")
	}
	if !terraformStateKeyRE.MatchString(tf.StateKey) {
		problems = append(problems, prefix+".state_key must be a stable state identifier")
	}
	if len(target.AllowedRefs) != 1 || target.AllowedRefs[0] == "" || strings.ContainsAny(target.AllowedRefs[0], "*?[]\\\n\r") || strings.HasPrefix(target.AllowedRefs[0], "refs/") {
		problems = append(problems, fmt.Sprintf("targets.%s.allowed_refs must name exactly one deployment branch", name))
	}
	return problems
}
