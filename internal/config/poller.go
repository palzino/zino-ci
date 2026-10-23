package config

import (
	"fmt"
	"path"
	"strings"
)

func (c *Config) validateGitHubPoller() []string {
	var problems []string
	if c.GitHubPoller.IntervalSeconds < 1 {
		problems = append(problems, "github_poller.interval_seconds must be positive")
	}
	for key, repo := range c.Repos {
		if repo.PollWorkflow != "" && (len(repo.PollRefs) == 0 || strings.ContainsAny(repo.PollWorkflow, "/\\?#") || (!strings.HasSuffix(repo.PollWorkflow, ".yml") && !strings.HasSuffix(repo.PollWorkflow, ".yaml"))) {
			problems = append(problems, fmt.Sprintf("repos.%s.poll_workflow requires poll_refs and a workflow filename", key))
		}
		if len(repo.PollRefs) == 0 {
			continue
		}
		if repo.Provider != "github" {
			problems = append(problems, fmt.Sprintf("repos.%s.poll_refs requires provider github", key))
		}
		if !gitHubComponent(repo.Owner) || !gitHubComponent(repo.Name) {
			problems = append(problems, fmt.Sprintf("repos.%s polling requires a valid owner and name", key))
		}
		seen := map[string]bool{}
		for _, ref := range repo.PollRefs {
			if ref == "" || strings.TrimSpace(ref) != ref || strings.ContainsAny(ref, "*?[\\ ~^:\x00\t\r\n") || strings.HasPrefix(ref, "refs/") || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") {
				problems = append(problems, fmt.Sprintf("repos.%s.poll_refs must contain explicit branch names, got %q", key, ref))
			}
			if seen[ref] {
				problems = append(problems, fmt.Sprintf("repos.%s.poll_refs contains duplicate %q", key, ref))
			}
			seen[ref] = true
			allowed := false
			for _, pattern := range repo.AllowedRefs {
				match, err := path.Match(pattern, ref)
				if pattern == "**" || pattern == ref || (err == nil && match) {
					allowed = true
				}
			}
			if !allowed {
				problems = append(problems, fmt.Sprintf("repos.%s.poll_refs branch %q is outside allowed_refs", key, ref))
			}
		}
	}
	return problems
}

func gitHubComponent(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
