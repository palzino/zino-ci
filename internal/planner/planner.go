package planner

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"zino-ci/internal/config"
)

// RejectionKind classifies why a webhook push was refused so the dashboard can
// hide expected branch gating without hiding genuine misconfiguration.
type RejectionKind string

const (
	// RejectionExpectedGating marks refusals that are normal operation: pushes
	// to branches the repo configuration does not deploy.
	RejectionExpectedGating RejectionKind = "branch-gating"
	// RejectionUnexpected marks every other refusal: unconfigured repos,
	// unnormalizable refs, or anything unrecognized. These must stay visible.
	RejectionUnexpected RejectionKind = "other"
)

// ErrRefNotAllowed is the sentinel for expected branch gating. Match it with
// errors.Is; never branch on error text.
var ErrRefNotAllowed = rejectionError{kind: RejectionExpectedGating}

// ErrRepoNotConfigured is the sentinel for pushes to repos without config.
var ErrRepoNotConfigured = rejectionError{kind: RejectionUnexpected, code: "repo-not-configured"}

// ErrRefNotNormalizable is the sentinel for refs that cannot be normalized.
var ErrRefNotNormalizable = rejectionError{kind: RejectionUnexpected, code: "ref-not-normalizable"}

// rejectionError pairs a stable human-readable message with a kind that
// errors.Is can match. The ref-gating message text is load-bearing: migration
// 000003 backfills historic rejected jobs by matching the phrase "is not
// allowed for repo", and jobs.RejectionKind falls back to the same phrase for
// legacy rows. Do not reword it without updating both.
type rejectionError struct {
	kind RejectionKind
	code string
	msg  string
}

func (e rejectionError) Error() string { return e.msg }

func (e rejectionError) Is(target error) bool {
	other, ok := target.(rejectionError)
	return ok && other.kind == e.kind && other.code == e.code
}

// RejectionKindOf maps a planner error to its rejection kind. Unrecognized
// errors classify conservatively as unexpected so they are never hidden.
func RejectionKindOf(err error) RejectionKind {
	var re rejectionError
	if errors.As(err, &re) {
		return re.kind
	}
	return RejectionUnexpected
}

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
	Retry         bool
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

// PlanRetry preserves the original target set but resolves its execution
// dependencies against the current configuration. A retry cannot bypass a
// removed repository, branch restriction, or moved/removed target.
func PlanRetry(cfg *config.Config, original Plan) (Plan, error) {
	repoKey, repo, ok := findRepo(cfg, original.RepoName)
	if !ok {
		return Plan{}, fmt.Errorf("repository %q is no longer configured", original.RepoName)
	}
	if original.Ref == "" || !matchesRef(repo.AllowedRefs, original.Ref) {
		return Plan{}, fmt.Errorf("branch %q is no longer allowed", original.Ref)
	}
	if len(original.Targets) == 0 {
		return Plan{}, fmt.Errorf("this job has no deployment targets to retry")
	}
	for _, name := range original.Targets {
		target, ok := cfg.Targets[name]
		checkout, checkoutOK := cfg.Checkouts[target.Checkout]
		if !ok || !checkoutOK || checkout.Repo != repoKey {
			return Plan{}, fmt.Errorf("target %q is no longer configured for this repository", name)
		}
		if len(target.AllowedRefs) > 0 && !matchesRef(target.AllowedRefs, original.Ref) {
			return Plan{}, fmt.Errorf("target %q no longer allows branch %q", name, original.Ref)
		}
	}
	original.Retry = true
	original.RepoKey = repoKey
	original.Checkouts = uniqueCheckouts(cfg, original.Targets)
	original.RolloutGroups = matchedRolloutGroups(cfg, repoKey, original.Ref, original.Targets)
	original.Message = "retry queued"
	return original, nil
}

func PlanGiteaPush(cfg *config.Config, payload GiteaPushPayload) (Plan, error) {
	repoKey, repoCfg, ok := findRepo(cfg, payload.Repository.Name)
	if !ok {
		return Plan{}, rejectionError{kind: RejectionUnexpected, code: ErrRepoNotConfigured.code, msg: fmt.Sprintf("repo %q is not configured", payload.Repository.Name)}
	}

	ref := NormalizeRef(payload.Ref)
	if ref == "" {
		return Plan{}, rejectionError{kind: RejectionUnexpected, code: ErrRefNotNormalizable.code, msg: fmt.Sprintf("unable to normalize ref %q", payload.Ref)}
	}

	if !matchesRef(repoCfg.AllowedRefs, ref) {
		return Plan{}, rejectionError{kind: RejectionExpectedGating, msg: fmt.Sprintf("ref %q is not allowed for repo %q", ref, repoCfg.Name)}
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
