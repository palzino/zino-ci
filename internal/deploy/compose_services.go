package deploy

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"zino-ci/internal/config"
	"zino-ci/internal/planner"
)

// composeServiceNameRE matches docker compose service names (project-safe identifiers).
var composeServiceNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

type composeReconcileKind int

const (
	composeReconcileApply composeReconcileKind = iota
	composeReconcileTopology
)

func (k composeReconcileKind) String() string {
	switch k {
	case composeReconcileApply:
		return "apply"
	case composeReconcileTopology:
		return "topology"
	default:
		return "unknown"
	}
}

// planComposeReconcile decides whether a git-compose target should do a
// path-scoped apply or a full topology reconcile.
//
// Topology runs when service_paths is unset (legacy full allowlist apply) or
// when changed paths hit the compose file / reconcile_all_paths.
// Apply runs for service_paths matches and returns the selected service names.
func planComposeReconcile(target config.Target, changedPaths []string) (composeReconcileKind, []string, error) {
	relevant := filterIgnoredPaths(changedPaths, target.IgnorePaths)

	if len(target.ServicePaths) == 0 || matchesReconcileAll(target, relevant) {
		return composeReconcileTopology, nil, nil
	}

	selected, err := selectComposeServices(target, changedPaths)
	if err != nil {
		return 0, nil, err
	}
	return composeReconcileApply, selected, nil
}

// selectComposeServices picks which compose services to reconcile for a
// path-scoped git-compose apply from the job's changed paths.
//
// When service_paths is unset, all allowed_services are returned (legacy
// behavior). When set, only mapped services are returned, unless a changed
// path matches the compose file or reconcile_all_paths (caller should use
// planComposeReconcile for that split).
func selectComposeServices(target config.Target, changedPaths []string) ([]string, error) {
	allowed := uniqueSorted(target.AllowedServices)
	if len(target.ServicePaths) == 0 {
		return allowed, nil
	}

	relevant := filterIgnoredPaths(changedPaths, target.IgnorePaths)
	if matchesReconcileAll(target, relevant) {
		return allowed, nil
	}

	allowedSet := toSet(allowed)
	selected := map[string]struct{}{}
	for service, patterns := range target.ServicePaths {
		if _, ok := allowedSet[service]; !ok {
			continue
		}
		for _, changedPath := range relevant {
			if planner.MatchesPath(patterns, changedPath) {
				selected[service] = struct{}{}
				break
			}
		}
	}

	if len(selected) == 0 {
		return nil, fmt.Errorf("no compose services matched changed paths")
	}

	return setToSorted(selected), nil
}

func filterIgnoredPaths(changedPaths, ignorePatterns []string) []string {
	if len(changedPaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(changedPaths))
	for _, changedPath := range changedPaths {
		if planner.MatchesPath(ignorePatterns, changedPath) {
			continue
		}
		out = append(out, changedPath)
	}
	return out
}

func matchesReconcileAll(target config.Target, changedPaths []string) bool {
	composeFile := strings.TrimSpace(target.ComposeFile)
	for _, changedPath := range changedPaths {
		if composeFile != "" && matchesComposeFile(composeFile, changedPath) {
			return true
		}
		if planner.MatchesPath(target.ReconcileAllPaths, changedPath) {
			return true
		}
	}
	return false
}

func matchesComposeFile(composeFile, changedPath string) bool {
	return strings.TrimSpace(composeFile) != "" &&
		strings.TrimSpace(changedPath) == strings.TrimSpace(composeFile)
}

// intersectServices returns sorted values present in both lists.
func intersectServices(left, right []string) []string {
	rightSet := toSet(uniqueSorted(right))
	out := make([]string, 0)
	for _, service := range uniqueSorted(left) {
		if _, ok := rightSet[service]; ok {
			out = append(out, service)
		}
	}
	return out
}

// differenceServices returns sorted values in left that are not in right.
func differenceServices(left, right []string) []string {
	rightSet := toSet(uniqueSorted(right))
	out := make([]string, 0)
	for _, service := range uniqueSorted(left) {
		if _, ok := rightSet[service]; !ok {
			out = append(out, service)
		}
	}
	return out
}

func parseComposeServices(output string) []string {
	var services []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !composeServiceNameRE.MatchString(line) {
			continue
		}
		services = append(services, line)
	}
	return uniqueSorted(services)
}

func composeConfigServicesCommand(composeFile string) string {
	// stderr discarded: SSH CombinedOutput would otherwise treat compose
	// warnings as service names.
	return fmt.Sprintf("docker compose -f %s config --services 2>/dev/null", shellQuote(composeFile))
}

// composeUpCommand renders compose up; a non-empty overrideFile is layered
// after the base compose file (used to pin built images by digest).
func composeUpCommand(composeFile, overrideFile string, services []string, removeOrphans, pull bool) string {
	var b strings.Builder
	b.WriteString("docker compose -f ")
	b.WriteString(shellQuote(composeFile))
	if overrideFile != "" {
		b.WriteString(" -f ")
		b.WriteString(shellQuote(overrideFile))
	}
	b.WriteString(" up -d")
	if removeOrphans {
		b.WriteString(" --remove-orphans")
	}
	if pull {
		b.WriteString(" --pull always")
	}
	if len(services) > 0 {
		b.WriteByte(' ')
		b.WriteString(strings.Join(services, " "))
	}
	return b.String()
}

func uniqueSorted(values []string) []string {
	return setToSorted(toSet(values))
}

func toSet(values []string) map[string]struct{} {
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		seen[value] = struct{}{}
	}
	return seen
}

func setToSorted(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
