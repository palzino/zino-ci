package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"zino-ci/internal/buildinfo"
	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
)

// Self-restart ordering (ZDX-58). PHASE0-SELF-DEPLOY.md lists the job steps
// this produces as an operator sees them.
//
// A self_restart target's deploy steps restart the zino-ci process that is
// executing the job. Nothing scheduled after that point runs in this process:
// rc-service stops it (main does not wait for in-flight jobs) and the new
// process's startup reclamation records the outcome. So:
//
//   - checkouts holding a self_restart target run after every other checkout;
//   - within a checkout, self_restart targets run after the other targets;
//   - satisfied_by_self_restart targets (the config reload) are deferred. Once
//     the restart target's build has succeeded and it is about to deploy, they
//     are recorded as skipped (the restarted process loads the new config). If
//     the restart target fails before that, they run normally afterwards.

type selfRestartOrder struct {
	normal    []string
	restart   []string
	satisfied []string
}

// orderSelfRestartTargets partitions one checkout's (sorted) targets.
// satisfied_by_self_restart targets are deferred only when a restart target is
// actually in the job; otherwise they are ordinary targets.
func orderSelfRestartTargets(cfg *config.Config, targetNames []string) selfRestartOrder {
	var order selfRestartOrder
	for _, name := range targetNames {
		if cfg.Targets[name].SelfRestart {
			order.restart = append(order.restart, name)
		}
	}
	for _, name := range targetNames {
		target := cfg.Targets[name]
		switch {
		case target.SelfRestart:
		case target.SatisfiedBySelfRestart && len(order.restart) > 0:
			order.satisfied = append(order.satisfied, name)
		default:
			order.normal = append(order.normal, name)
		}
	}
	return order
}

// selfRestartCheckoutsLast moves checkouts holding a planned self_restart
// target to the end, keeping the planner's order otherwise.
func selfRestartCheckoutsLast(cfg *config.Config, targets, checkouts []string) []string {
	restarting := map[string]bool{}
	for _, name := range targets {
		if target := cfg.Targets[name]; target.SelfRestart {
			restarting[target.Checkout] = true
		}
	}
	ordered := append([]string(nil), checkouts...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return !restarting[ordered[i]] && restarting[ordered[j]]
	})
	return ordered
}

// recordSelfRestartPending writes the marker step the replacement process
// reads on startup to verify the restart installed the expected build.
func (e *Engine) recordSelfRestartPending(ctx context.Context, jobID, repo, targetName string, target config.Target, expectedRevision string) {
	current := buildinfo.Current()
	output := jobs.FormatSelfRestartPending(jobs.SelfRestartPending{
		ExpectedRevision: expectedRevision,
		PreviousInstance: current.InstanceID,
		PreviousRevision: current.Revision,
	})
	now := time.Now().UTC()
	if err := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, target.Checkout, jobs.SelfRestartPendingStep, "self-restart pending", jobs.StepSucceeded, output, now, now); err != nil {
		logger.Log.WarnContext(ctx, "self_restart_pending_store_failed",
			"module", "deploy",
			"job_id", jobID,
			"target", targetName,
			"error", err,
		)
	}
}

// recordSatisfiedBySelfRestart records a deferred target as explicitly skipped
// because the pending self-restart makes it redundant.
func (e *Engine) recordSatisfiedBySelfRestart(ctx context.Context, jobID, repo, targetName, restartTarget string) {
	note := fmt.Sprintf("satisfied by self-restart of %s in this job: the restarted process loads the new config; not run, to avoid racing the restart", restartTarget)
	e.recordInfoStepBestEffort(ctx, jobID, repo, targetName, "", "skipped: satisfied by self-restart", note)
	e.recordTargetResult(ctx, jobID, targetName, jobs.TargetSkipped, note)
	logger.Log.InfoContext(ctx, "deployment_target_satisfied_by_self_restart",
		"module", "deploy",
		"job_id", jobID,
		"repo", repo,
		"target", targetName,
		"restart_target", restartTarget,
	)
}

// capturePostWaitBaselines reads, before a target deploys, the current value
// of each post wait's expect_json_changed field. A failed read leaves the
// baseline empty, so any non-empty value later counts as changed.
func (e *Engine) capturePostWaitBaselines(ctx context.Context, waits []config.HTTPWait) []string {
	var baselines []string
	for i, wait := range waits {
		field := strings.TrimSpace(wait.ExpectJSONChanged)
		if field == "" {
			continue
		}
		if baselines == nil {
			baselines = make([]string, len(waits))
		}
		method := strings.ToUpper(strings.TrimSpace(wait.Method))
		if method == "" {
			method = "GET"
		}
		baselines[i] = e.readJSONField(ctx, method, wait.URL, field, secondsOrDefault(wait.RequestTimeoutSec, 10))
	}
	return baselines
}

func (e *Engine) readJSONField(ctx context.Context, method, url, field string, timeout time.Duration) string {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, url, nil)
	if err != nil {
		return ""
	}
	client := e.http
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var payload map[string]any
	if err := json.Unmarshal([]byte(readLimitedBody(resp.Body)), &payload); err != nil {
		return ""
	}
	return jsonFieldString(payload, field)
}

// jsonFieldString renders a top-level JSON field for comparison; missing and
// null are "".
func jsonFieldString(payload map[string]any, field string) string {
	value, ok := payload[field]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return fmt.Sprint(value)
}
