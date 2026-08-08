package planner

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"zino-ci/internal/config"
)

type GiteaPushPayload struct {
	Ref        string           `json:"ref"`
	Before     string           `json:"before"`
	After      string           `json:"after"`
	Repository GiteaRepository  `json:"repository"`
	Commits    []GiteaCommit    `json:"commits"`
	HeadCommit *GiteaCommitHead `json:"head_commit"`
}

type GiteaRepository struct {
	Name     string `json:"name"`
	FullName string `json:"full_name"`
}

type GiteaCommit struct {
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
}

type GiteaCommitHead struct {
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
}

type Plan struct {
	RepoKey       string
	RepoName      string
	Ref           string
	Before        string
	After         string
	ChangedPaths  []string
	Targets       []string
	Checkouts     []string
	RolloutGroups []string
	Message       string
}

func PlanGiteaPush(cfg *config.Config, payload GiteaPushPayload) (Plan, error) {
	repoKey, repoCfg, ok := findRepo(cfg, payload.Repository.Name)
	if !ok {
		return Plan{}, fmt.Errorf("repo %q is not configured", payload.Repository.Name)
	}

	ref := NormalizeRef(payload.Ref)
	if ref == "" {
		return Plan{}, fmt.Errorf("unable to normalize ref %q", payload.Ref)
	}

	if !matchesRef(repoCfg.AllowedRefs, ref) {
		return Plan{}, fmt.Errorf("ref %q is not allowed for repo %q", ref, repoCfg.Name)
	}

	changedPaths := ChangedPaths(payload)

	targets := matchedTargets(cfg, repoKey, ref, changedPaths)
	checkouts := uniqueCheckouts(cfg, targets)
	groups := matchedRolloutGroups(cfg, repoKey, ref, targets)

	message := "targets matched"
	if len(targets) == 0 {
		message = "no targets matched changed paths"
	}

	return Plan{
		RepoKey:       repoKey,
		RepoName:      repoCfg.Name,
		Ref:           ref,
		Before:        payload.Before,
		After:         payload.After,
		ChangedPaths:  changedPaths,
		Targets:       targets,
		Checkouts:     checkouts,
		RolloutGroups: groups,
		Message:       message,
	}, nil
}

func ChangedPaths(payload GiteaPushPayload) []string {
	seen := map[string]struct{}{}
	var paths []string

	appendPaths := func(values []string) {
		for _, value := range values {
			if _, ok := seen[value]; ok || value == "" {
				continue
			}
			seen[value] = struct{}{}
			paths = append(paths, value)
		}
	}

	for _, commit := range payload.Commits {
		appendPaths(commit.Added)
		appendPaths(commit.Modified)
		appendPaths(commit.Removed)
	}

	if payload.HeadCommit != nil {
		appendPaths(payload.HeadCommit.Added)
		appendPaths(payload.HeadCommit.Modified)
		appendPaths(payload.HeadCommit.Removed)
	}

	sort.Strings(paths)
	return paths
}

func NormalizeRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}

	if strings.HasPrefix(ref, "refs/heads/") {
		return strings.TrimPrefix(ref, "refs/heads/")
	}

	return path.Base(ref)
}

func findRepo(cfg *config.Config, repoName string) (string, config.Repo, bool) {
	for key, repo := range cfg.Repos {
		if repo.Name == repoName {
			return key, repo, true
		}
	}

	return "", config.Repo{}, false
}

func matchedTargets(cfg *config.Config, repoKey, ref string, changedPaths []string) []string {
	var matches []string

	for name, target := range cfg.Targets {
		checkout := cfg.Checkouts[target.Checkout]
		if checkout.Repo != repoKey {
			continue
		}
		if len(target.AllowedRefs) > 0 && !matchesRef(target.AllowedRefs, ref) {
			continue
		}

		if matchesTargetPaths(target.WatchPaths, target.IgnorePaths, changedPaths) {
			matches = append(matches, name)
		}
	}

	sort.Strings(matches)
	return matches
}

func matchedRolloutGroups(cfg *config.Config, repoKey, ref string, targets []string) []string {
	targetSet := map[string]struct{}{}
	for _, target := range targets {
		targetSet[target] = struct{}{}
	}

	var groups []string
	for name, group := range cfg.RolloutGroups {
		if group.Repo != repoKey || group.Ref != ref {
			continue
		}

		for _, target := range group.Targets {
			if _, ok := targetSet[target]; ok {
				groups = append(groups, name)
				break
			}
		}
	}

	sort.Strings(groups)
	return groups
}

func uniqueCheckouts(cfg *config.Config, targets []string) []string {
	seen := map[string]struct{}{}
	var checkouts []string

	for _, targetName := range targets {
		target := cfg.Targets[targetName]
		if _, ok := seen[target.Checkout]; ok {
			continue
		}
		seen[target.Checkout] = struct{}{}
		checkouts = append(checkouts, target.Checkout)
	}

	sort.Strings(checkouts)
	return checkouts
}

func matchesTargetPaths(includePatterns, ignorePatterns, changedPaths []string) bool {
	if len(includePatterns) == 0 || len(changedPaths) == 0 {
		return false
	}

	for _, changedPath := range changedPaths {
		if !matchesPath(includePatterns, changedPath) {
			continue
		}
		if matchesPath(ignorePatterns, changedPath) {
			continue
		}
		return true
	}

	return false
}

func matchesRef(patterns []string, ref string) bool {
	return matchesPath(patterns, ref)
}

// MatchesPath reports whether changedPath matches any of the patterns.
func MatchesPath(patterns []string, changedPath string) bool {
	for _, pattern := range patterns {
		if matchPattern(pattern, changedPath) {
			return true
		}
	}

	return false
}

func matchesPath(patterns []string, changedPath string) bool {
	return MatchesPath(patterns, changedPath)
}

func matchPattern(pattern, changedPath string) bool {
	pattern = strings.TrimSpace(pattern)
	changedPath = strings.TrimSpace(changedPath)

	switch {
	case pattern == "" || changedPath == "":
		return false
	case pattern == "**":
		return true
	case strings.HasSuffix(pattern, "/**"):
		prefix := strings.TrimSuffix(pattern, "/**")
		return changedPath == prefix || strings.HasPrefix(changedPath, prefix+"/")
	case strings.Contains(pattern, "**"):
		return matchDoubleStar(pattern, changedPath)
	default:
		matched, err := path.Match(pattern, changedPath)
		return err == nil && matched
	}
}

// matchDoubleStar matches globs that contain "**" (e.g. "**/*.md").
// Go's path.Match does not treat "**" as recursive, so we handle it here.
func matchDoubleStar(pattern, changedPath string) bool {
	if !strings.Contains(pattern, "**") {
		matched, err := path.Match(pattern, changedPath)
		return err == nil && matched
	}

	parts := strings.SplitN(pattern, "**", 2)
	prefix := parts[0]
	suffix := parts[1]

	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		return false
	}
	prefix = strings.TrimSuffix(prefix, "/")

	if prefix != "" && changedPath != prefix && !strings.HasPrefix(changedPath, prefix+"/") {
		return false
	}

	remainder := changedPath
	if prefix != "" {
		if changedPath == prefix {
			remainder = ""
		} else {
			remainder = strings.TrimPrefix(changedPath, prefix+"/")
		}
	}

	suffix = strings.TrimPrefix(suffix, "/")
	if suffix == "" {
		return true
	}
	if strings.Contains(suffix, "**") {
		return matchDoubleStar(suffix, remainder)
	}

	if matchPlain(suffix, remainder) {
		return true
	}
	for i := 0; i < len(remainder); i++ {
		if remainder[i] != '/' {
			continue
		}
		if matchPlain(suffix, remainder[i+1:]) {
			return true
		}
	}
	return false
}

func matchPlain(pattern, changedPath string) bool {
	if pattern == "" {
		return changedPath == ""
	}
	matched, err := path.Match(pattern, changedPath)
	return err == nil && matched
}
