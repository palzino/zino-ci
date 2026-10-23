package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"zino-ci/internal/config"
	"zino-ci/internal/logger"
)

const imageOverrideCleanupTimeout = 30 * time.Second

var (
	gitRevisionRE    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256DigestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	remoteTempPathRE = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// imageBuildsForServices returns the configured builds whose service is being
// reconciled, so unselected or removed services are never built.
func imageBuildsForServices(builds []config.ImageBuild, desired []string) []config.ImageBuild {
	var out []config.ImageBuild
	for _, build := range builds {
		if slices.Contains(desired, build.Service) {
			out = append(out, build)
		}
	}
	return out
}

// buildComposeImages builds and pushes each image tagged with the checkout's
// HEAD revision and returns service -> immutable repo@sha256 references.
func (e *Engine) buildComposeImages(ctx context.Context, jobID, repo, targetName string, target config.Target, host config.Host, cwd string, builds []config.ImageBuild) (map[string]string, error) {
	output, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "image build revision", host, cwd, "git rev-parse HEAD")
	if err != nil {
		return nil, err
	}
	revision := strings.TrimSpace(output)
	if !gitRevisionRE.MatchString(revision) {
		return nil, fmt.Errorf("target %s: git rev-parse HEAD returned invalid revision %q", targetName, summarizeOutput(revision, 200))
	}

	pins := make(map[string]string, len(builds))
	for _, build := range builds {
		tagged := build.Image + ":" + revision
		buildCommand := fmt.Sprintf("docker build --platform %s --label %s -t %s %s",
			shellQuote(build.Platform),
			shellQuote("org.opencontainers.image.revision="+revision),
			shellQuote(tagged),
			shellQuote(build.Context),
		)
		if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "image build "+build.Service, host, cwd, buildCommand); err != nil {
			return nil, err
		}
		if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "image push "+build.Service, host, cwd, "docker push "+shellQuote(tagged)); err != nil {
			return nil, err
		}
		inspectCommand := "docker image inspect --format '{{json .RepoDigests}}' " + shellQuote(tagged)
		output, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "image digest "+build.Service, host, cwd, inspectCommand)
		if err != nil {
			return nil, err
		}
		digest, err := selectRepoDigest(output, build.Image)
		if err != nil {
			return nil, fmt.Errorf("target %s: image %s: %w", targetName, tagged, err)
		}
		pinned := build.Image + "@" + digest
		pins[build.Service] = pinned
		e.recordInfoStepBestEffort(ctx, jobID, repo, targetName, target.Checkout, "image pinned "+build.Service,
			fmt.Sprintf("service=%s revision=%s image=%s", build.Service, revision, pinned))
	}
	return pins, nil
}

// selectRepoDigest picks the single sha256 digest RepoDigests reports for
// exactly the configured repository.
func selectRepoDigest(output, repository string) (string, error) {
	var repoDigests []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &repoDigests); err != nil {
		return "", fmt.Errorf("parse RepoDigests %q: %w", summarizeOutput(output, 200), err)
	}
	var digests []string
	for _, entry := range repoDigests {
		digest, ok := strings.CutPrefix(entry, repository+"@")
		if !ok || !sha256DigestRE.MatchString(digest) || slices.Contains(digests, digest) {
			continue
		}
		digests = append(digests, digest)
	}
	switch len(digests) {
	case 0:
		return "", fmt.Errorf("no sha256 RepoDigest for %s in %q", repository, summarizeOutput(output, 200))
	case 1:
		return digests[0], nil
	default:
		return "", fmt.Errorf("ambiguous RepoDigests for %s: %v", repository, digests)
	}
}

// composeImageOverride renders a compose override pinning each service image.
func composeImageOverride(pins map[string]string) ([]byte, error) {
	services := make(map[string]map[string]string, len(pins))
	for service, image := range pins {
		services[service] = map[string]string{"image": image}
	}
	return json.Marshal(map[string]any{"services": services})
}

// writeComposeImageOverride writes the pin override to a remote temp file and
// returns its path plus a cleanup that removes it regardless of ctx state.
// cleanup is always non-nil and safe to call.
func (e *Engine) writeComposeImageOverride(ctx context.Context, jobID, repo, targetName string, target config.Target, host config.Host, cwd string, pins map[string]string) (string, func(), error) {
	noop := func() {}
	content, err := composeImageOverride(pins)
	if err != nil {
		return "", noop, fmt.Errorf("target %s: render compose image override: %w", targetName, err)
	}

	output, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "compose image override tempfile", host, cwd, "mktemp")
	path := strings.TrimSpace(output)
	if err != nil {
		return "", noop, err
	}
	if !remoteTempPathRE.MatchString(path) || strings.Contains(path, "..") {
		return "", noop, fmt.Errorf("target %s: mktemp returned invalid path %q", targetName, summarizeOutput(path, 200))
	}
	cleanup := func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), imageOverrideCleanupTimeout)
		defer cancel()
		if out, err := e.remote.Run(cleanupCtx, host, cwd, "rm -f -- "+shellQuote(path)); err != nil {
			logger.Log.WarnContext(ctx, "compose_image_override_cleanup_failed",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"path", path,
				"output", summarizeOutput(out, 500),
				"error", err,
			)
		}
	}

	writeCommand := fmt.Sprintf("printf '%%s\\n' %s > %s", shellQuote(string(content)), shellQuote(path))
	if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "compose image override", host, cwd, writeCommand); err != nil {
		cleanup()
		return "", noop, err
	}
	return path, cleanup, nil
}
