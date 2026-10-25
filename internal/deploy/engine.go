package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/logger"
	"zino-ci/internal/notify"
	"zino-ci/internal/observability"
	"zino-ci/internal/planner"
)

const maxFailureOutputLength = 4000

type Engine struct {
	runtime *config.Runtime
	store   jobs.Store
	remote  RemoteRunner
	http    *http.Client
	locks   *keyedLocks
	timeout time.Duration
}

type Executor interface {
	Start(ctx context.Context, jobID string, plan planner.Plan)
}

type RemoteRunner interface {
	Run(ctx context.Context, host config.Host, workdir, command string) (string, error)
}

func NewEngine(runtime *config.Runtime, store jobs.Store, remote RemoteRunner) *Engine {
	return &Engine{
		runtime: runtime,
		store:   store,
		remote:  remote,
		http: &http.Client{
			Timeout:   10 * time.Second,
			Transport: otelhttp.NewTransport(http.DefaultTransport),
		},
		locks:   newKeyedLocks(),
		timeout: 30 * time.Minute,
	}
}

func (e *Engine) Start(ctx context.Context, jobID string, plan planner.Plan) {
	snapshot := e.runtime.Snapshot()
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	go e.runWithTraceparent(carrier["traceparent"], jobID, plan, snapshot.Config)
}

func (e *Engine) run(jobID string, plan planner.Plan, cfg *config.Config) {
	e.runWithParent(context.Background(), jobID, plan, cfg)
}

func (e *Engine) runWithTraceparent(traceparent, jobID string, plan planner.Plan, cfg *config.Config) {
	parent := context.Background()
	if traceparent != "" {
		parent = otel.GetTextMapPropagator().Extract(parent, propagation.MapCarrier{"traceparent": traceparent})
	}
	e.runWithParent(parent, jobID, plan, cfg)
}

func (e *Engine) runWithParent(parent context.Context, jobID string, plan planner.Plan, cfg *config.Config) {
	traceCtx, span := otel.Tracer(observability.TracerDeploy).Start(parent, "deploy.job")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("repo.name", plan.RepoName),
		attribute.String("git.ref", plan.Ref),
		attribute.String("git.after", plan.After),
		attribute.String("git.before", plan.Before),
		attribute.Int("target.count", len(plan.Targets)),
		attribute.Int("checkout.count", len(plan.Checkouts)),
	)

	ctx, cancel := context.WithTimeout(traceCtx, e.timeout)
	defer cancel()

	startedAt := time.Now().UTC()
	jobStarted := false
	defer func() {
		if r := recover(); r != nil {
			logger.Log.ErrorContext(ctx, "panic",
				"module", "deploy",
				"job_id", jobID,
				"repo", plan.RepoName,
				"ref", plan.Ref,
				"error", r,
				"stack", string(debug.Stack()),
			)
			if jobStarted {
				_, _ = e.persistJob(ctx, jobID, func(job *jobs.Job) error {
					job.Status = jobs.StatusFailed
					job.Message = fmt.Sprintf("panic: %v", r)
					job.ExecutionEndedAt = time.Now().UTC()
					return nil
				})
				observability.RecordJobCompleted(ctx, plan.RepoName, string(jobs.StatusFailed), plan.Targets, startedAt)
			}
			err := fmt.Errorf("panic: %v", r)
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
	}()
	if _, err := e.store.Update(ctx, jobID, func(job *jobs.Job) error {
		job.Status = jobs.StatusRunning
		job.Message = "execution started"
		job.ExecutionStartedAt = startedAt
		return nil
	}); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.Log.ErrorContext(ctx, "deployment_job_start_failed",
			"module", "deploy",
			"job_id", jobID,
			"error", err,
		)
		return
	}
	observability.RecordJobStarted(ctx, plan.RepoName, plan.Targets)
	jobStarted = true
	logger.Log.InfoContext(ctx, "deployment_job_started",
		"module", "deploy",
		"job_id", jobID,
		"repo", plan.RepoName,
		"ref", plan.Ref,
		"git_after", plan.After,
		"git_before", plan.Before,
		"targets", plan.Targets,
	)

	if err := e.execute(ctx, jobID, plan, cfg); err != nil {
		_, _ = e.persistJob(ctx, jobID, func(job *jobs.Job) error {
			job.Status = jobs.StatusFailed
			job.Message = err.Error()
			job.ExecutionEndedAt = time.Now().UTC()
			return nil
		})
		observability.RecordJobCompleted(ctx, plan.RepoName, string(jobs.StatusFailed), plan.Targets, startedAt)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.Log.ErrorContext(ctx, "deployment_job_failed",
			"module", "deploy",
			"job_id", jobID,
			"repo", plan.RepoName,
			"ref", plan.Ref,
			"git_after", plan.After,
			"targets", plan.Targets,
			"error", err,
		)
		emailCtx, cancelEmail := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelEmail()
		if emailErr := notify.SendDeploymentFailure(emailCtx, cfg.Email, jobID, plan.RepoName, plan.Ref, err.Error(), plan.Targets); emailErr != nil {
			logger.Log.ErrorContext(ctx, "deployment_failure_email_failed",
				"module", "deploy",
				"job_id", jobID,
				"error", emailErr,
			)
		}
		return
	}

	_, _ = e.persistJob(ctx, jobID, func(job *jobs.Job) error {
		job.Status = jobs.StatusSucceeded
		job.Message = "deployment completed"
		job.ExecutionEndedAt = time.Now().UTC()
		return nil
	})
	observability.RecordJobCompleted(ctx, plan.RepoName, string(jobs.StatusSucceeded), plan.Targets, startedAt)
	span.SetStatus(codes.Ok, "")
	logger.Log.InfoContext(ctx, "deployment_job_succeeded",
		"module", "deploy",
		"job_id", jobID,
		"repo", plan.RepoName,
		"ref", plan.Ref,
		"git_after", plan.After,
		"targets", plan.Targets,
	)
}

// persistJob writes terminal job state using a context that outlives deploy cancellation/timeouts.
func (e *Engine) persistJob(ctx context.Context, jobID string, mutate func(*jobs.Job) error) (jobs.Job, error) {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return e.store.Update(persistCtx, jobID, mutate)
}

func (e *Engine) execute(ctx context.Context, jobID string, plan planner.Plan, cfg *config.Config) error {
	var failures []targetFailure

	for _, checkoutName := range selfRestartCheckoutsLast(cfg, plan.Targets, plan.Checkouts) {
		checkout := cfg.Checkouts[checkoutName]
		host := cfg.Hosts[checkout.Host]
		targetNames := targetsForCheckout(cfg, plan.Targets, checkoutName)

		unlockCheckout := e.acquireLock(ctx, "checkout:"+checkoutName, "checkout", checkoutName)

		preComposeServices := e.capturePreComposeServices(ctx, jobID, plan, cfg, targetNames, host, checkout.Cwd)

		checkoutReady := true
		var checkoutErr error
		var checkoutHead string
		if checkout.RequiresSync() {
			var syncErr error
			for _, name := range targetNames {
				if cfg.Targets[name].CertbotDomainSuffix != "" {
					syncErr = e.checkNginxCheckout(ctx, jobID, plan.RepoName, name, cfg.Targets[name], host, checkout.Cwd, plan.Ref)
					break
				}
			}
			if syncErr == nil {
				revision := terraformRevision(cfg, targetNames, plan.After)
				if plan.Retry && plan.After != "" {
					revision = plan.After
				}
				checkoutHead, syncErr = e.syncCheckoutHead(ctx, jobID, plan.RepoName, checkoutName, host, checkout.Cwd, plan.Ref, revision)
			}
			if err := syncErr; err != nil {
				checkoutReady = false
				checkoutErr = err
				logger.Log.ErrorContext(ctx, "deployment_checkout_failed",
					"module", "deploy",
					"job_id", jobID,
					"repo", plan.RepoName,
					"checkout", checkoutName,
					"error", err,
				)
			}
		}

		runTarget := func(targetName string, beforeDeploy func(context.Context)) {
			unlockTarget := e.acquireLock(ctx, "target:"+targetName, "target", targetName)
			defer unlockTarget()
			if !checkoutReady {
				failures = append(failures, targetFailure{
					Target:   targetName,
					Checkout: checkoutName,
					Reason:   fmt.Sprintf("skipped: checkout sync failed: %v", checkoutErr),
				})
				e.recordTargetResult(ctx, jobID, targetName, jobs.TargetSkipped,
					fmt.Sprintf("checkout sync failed: %v", checkoutErr))
				logger.Log.WarnContext(ctx, "deployment_target_skipped",
					"module", "deploy",
					"job_id", jobID,
					"repo", plan.RepoName,
					"target", targetName,
					"checkout", checkoutName,
					"reason", checkoutErr,
				)
				return
			}

			if err := e.executeTarget(ctx, jobID, plan.RepoName, plan.Ref, plan.After, targetName, plan.ChangedPaths, preComposeServices[targetName], cfg, beforeDeploy); err != nil {
				failures = append(failures, targetFailure{
					Target: targetName,
					Reason: err.Error(),
				})
				e.recordTargetResult(ctx, jobID, targetName, jobs.TargetFailed, err.Error())
				logger.Log.ErrorContext(ctx, "deployment_target_failed",
					"module", "deploy",
					"job_id", jobID,
					"repo", plan.RepoName,
					"target", targetName,
					"error", err,
				)
				return
			}
			e.recordTargetResult(ctx, jobID, targetName, jobs.TargetSucceeded, "")
		}

		// ZDX-58: a self_restart target replaces the process running this job,
		// so it runs last, and anything after its deploy phase never runs in
		// this process. Targets satisfied by that restart (the config reload)
		// are deferred: recorded as skipped once the restart is about to
		// happen, or run normally if the restart target fails before then.
		order := orderSelfRestartTargets(cfg, targetNames)
		for _, targetName := range order.normal {
			runTarget(targetName, nil)
		}
		satisfied := map[string]bool{}
		for _, restartName := range order.restart {
			runTarget(restartName, func(hookCtx context.Context) {
				e.recordSelfRestartPending(hookCtx, jobID, plan.RepoName, restartName, cfg.Targets[restartName], checkoutHead)
				for _, name := range order.satisfied {
					if satisfied[name] {
						continue
					}
					satisfied[name] = true
					e.recordSatisfiedBySelfRestart(hookCtx, jobID, plan.RepoName, name, restartName)
				}
			})
		}
		for _, targetName := range order.satisfied {
			if !satisfied[targetName] {
				runTarget(targetName, nil)
			}
		}

		unlockCheckout()
	}

	if len(failures) > 0 {
		succeeded := len(plan.Targets) - len(failures)
		if succeeded < 0 {
			succeeded = 0
		}
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.SetAttributes(
				attribute.Int("job.failed_targets", len(failures)),
				attribute.Int("job.succeeded_targets", succeeded),
			)
		}
		return formatTargetFailures(failures)
	}

	return nil
}

type targetFailure struct {
	Target   string
	Checkout string
	Reason   string
}

func formatTargetFailures(failures []targetFailure) error {
	parts := make([]string, 0, len(failures))
	for _, failure := range failures {
		if failure.Target != "" {
			parts = append(parts, fmt.Sprintf("target %s: %s", failure.Target, failure.Reason))
			continue
		}
		if failure.Checkout != "" {
			parts = append(parts, fmt.Sprintf("checkout %s: %s", failure.Checkout, failure.Reason))
			continue
		}
		parts = append(parts, failure.Reason)
	}
	return fmt.Errorf("%d target(s) failed: %s", len(failures), strings.Join(parts, "; "))
}

// recordTargetResult persists the per-target deployment outcome, upserting by
// target name so a retried step cannot duplicate entries. It is best-effort:
// a failed store write is logged but never changes the deployment result, and
// targets without a recorded result stay unknown for presentation.
func (e *Engine) recordTargetResult(ctx context.Context, jobID, targetName string, status jobs.TargetStatus, note string) {
	_, err := e.store.Update(ctx, jobID, func(job *jobs.Job) error {
		for i, existing := range job.TargetResults {
			if existing.Target == targetName {
				job.TargetResults[i].Status = status
				job.TargetResults[i].Note = note
				return nil
			}
		}
		job.TargetResults = append(job.TargetResults, jobs.TargetResult{
			Target: targetName,
			Status: status,
			Note:   note,
		})
		return nil
	})
	if err != nil {
		logger.Log.WarnContext(ctx, "deployment_target_result_store_failed",
			"module", "deploy",
			"job_id", jobID,
			"target", targetName,
			"status", string(status),
			"error", err,
		)
	}
}

func (e *Engine) syncCheckout(ctx context.Context, jobID, repo, checkoutName string, host config.Host, cwd, ref, revision string) error {
	_, err := e.syncCheckoutHead(ctx, jobID, repo, checkoutName, host, cwd, ref, revision)
	return err
}

// syncCheckoutHead syncs the checkout and returns the commit it now holds
// (the `git rev-parse HEAD` output), or "" when that is not a full SHA.
func (e *Engine) syncCheckoutHead(ctx context.Context, jobID, repo, checkoutName string, host config.Host, cwd, ref, revision string) (string, error) {
	ctx, span := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.checkout")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("checkout.name", checkoutName),
		attribute.String("host.address", host.Address),
		attribute.String("git.ref", ref),
	)

	resetCommand := "git reset --hard origin/" + shellQuote(ref)
	if revision != "" {
		if !gitRevisionRE.MatchString(revision) {
			return "", fmt.Errorf("checkout %s: invalid deployment revision", checkoutName)
		}
		resetCommand = "git reset --hard " + shellQuote(revision)
	}
	steps := []struct {
		name    string
		command string
	}{
		{name: "git fetch", command: "git fetch --all --prune"},
		{name: "git checkout", command: fmt.Sprintf("git checkout %s", shellQuote(ref))},
		{name: "git reset", command: resetCommand},
		{name: "git rev-parse", command: "git rev-parse HEAD"},
	}

	var head string
	for _, step := range steps {
		output, err := e.runStep(ctx, jobID, repo, checkoutName, "", checkoutName, step.name, host, cwd, step.command)
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return "", fmt.Errorf("checkout %s: %w", checkoutName, err)
		}
		if step.name == "git rev-parse" {
			if trimmed := strings.TrimSpace(output); gitRevisionRE.MatchString(trimmed) {
				head = trimmed
			}
		}
	}

	span.SetStatus(codes.Ok, "")
	return head, nil
}

func (e *Engine) capturePreComposeServices(ctx context.Context, jobID string, plan planner.Plan, cfg *config.Config, targetNames []string, host config.Host, cwd string) map[string][]string {
	pre := make(map[string][]string)
	for _, targetName := range targetNames {
		target := cfg.Targets[targetName]
		if target.Executor != "git-compose" {
			continue
		}
		kind, _, err := planComposeReconcile(target, plan.ChangedPaths)
		if err != nil || kind != composeReconcileTopology {
			continue
		}
		services, listErr := e.listComposeServices(ctx, jobID, plan.RepoName, targetName, target, host, cwd, "compose config services (pre-sync)")
		if listErr != nil {
			logger.Log.WarnContext(ctx, "compose_pre_services_unavailable",
				"module", "deploy",
				"job_id", jobID,
				"repo", plan.RepoName,
				"target", targetName,
				"error", listErr,
			)
			e.recordInfoStepBestEffort(ctx, jobID, plan.RepoName, targetName, target.Checkout, "compose pre-services",
				fmt.Sprintf("pre-sync compose service list unavailable: %v", listErr))
			continue
		}
		pre[targetName] = services
	}
	return pre
}

// beforeDeploy, when set, runs once after a build-type target's build steps
// succeed and before any stop/deploy step can restart its service.
func (e *Engine) executeTarget(ctx context.Context, jobID, repo, ref, revision, targetName string, changedPaths []string, preComposeServices []string, cfg *config.Config, beforeDeploy func(context.Context)) (err error) {
	ctx, span := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.target")
	defer span.End()

	target := cfg.Targets[targetName]
	checkoutCfg := cfg.Checkouts[target.Checkout]
	host := cfg.Hosts[checkoutCfg.Host]
	startedAt := time.Now().UTC()

	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("target.name", targetName),
		attribute.String("target.executor", target.Executor),
		attribute.String("checkout.name", target.Checkout),
		attribute.String("host.address", host.Address),
	)
	defer func() {
		status := "succeeded"
		if err != nil {
			status = "failed"
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		} else {
			span.SetStatus(codes.Ok, "")
		}
		observability.RecordTargetCompleted(ctx, repo, targetName, target.Executor, status, startedAt)
	}()

	if err = e.runHTTPActions(ctx, jobID, repo, targetName, "pre-http", target.PreHTTP); err != nil {
		return err
	}
	if err = e.waitHTTP(ctx, jobID, repo, targetName, "pre-wait-http", target.PreWaitHTTP, nil); err != nil {
		return err
	}
	postWaitBaselines := e.capturePostWaitBaselines(ctx, target.PostWaitHTTP)
	runBeforeDeploy := func() {
		if beforeDeploy != nil {
			beforeDeploy(ctx)
		}
	}

	switch target.Executor {
	case "docker-compose":
		for _, command := range target.Steps {
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "docker-compose", host, target.Workdir, command); err != nil {
				return err
			}
		}
	case "openrc-build":
		for _, command := range target.BuildSteps {
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		runBeforeDeploy()
		if strings.TrimSpace(target.ServiceControl.Stop) != "" {
			if err = e.runServiceStop(ctx, jobID, repo, targetName, target, host); err != nil {
				return err
			}
			for _, command := range target.DeploySteps {
				if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "deploy", host, target.Workdir, command); err != nil {
					return err
				}
			}
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "service start", host, target.Workdir, target.ServiceControl.Start); err != nil {
				return err
			}
		} else {
			for _, command := range target.DeploySteps {
				if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "deploy", host, target.Workdir, command); err != nil {
					return err
				}
			}
		}
	case "systemd-build":
		for _, command := range target.BuildSteps {
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		runBeforeDeploy()
		if err = e.runServiceStop(ctx, jobID, repo, targetName, target, host); err != nil {
			return err
		}
		for _, command := range target.DeploySteps {
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "deploy", host, target.Workdir, command); err != nil {
				return err
			}
		}
		if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "service start", host, target.Workdir, target.ServiceControl.Start); err != nil {
			return err
		}
	case "file-sync":
		if err = e.runFileSync(ctx, jobID, repo, targetName, target.Checkout, host, target.Workdir, target.Files); err != nil {
			return err
		}
	case "build-sync":
		for _, command := range target.BuildSteps {
			if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		if err = e.runFileSync(ctx, jobID, repo, targetName, target.Checkout, host, target.Workdir, target.Files); err != nil {
			return err
		}
	case "nginx-git":
		if target.CertbotDomainSuffix != "" {
			if err = e.executeNginxCertbot(ctx, jobID, repo, ref, targetName, target, host, checkoutCfg.Cwd); err != nil {
				return err
			}
			break
		}
		if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "nginx test", host, checkoutCfg.Cwd, target.ConfigTestCommand); err != nil {
			return err
		}
		if _, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "nginx reload", host, checkoutCfg.Cwd, target.ReloadCommand); err != nil {
			return err
		}
	case "terraform":
		if err = e.executeTerraform(ctx, jobID, repo, ref, revision, targetName, target, host, checkoutCfg.Cwd); err != nil {
			return err
		}
	case "git-compose":
		if err = e.executeGitCompose(ctx, jobID, repo, targetName, target, host, checkoutCfg.Cwd, changedPaths, preComposeServices, span); err != nil {
			return err
		}
	default:
		return fmt.Errorf("target %s: executor %s is not implemented", targetName, target.Executor)
	}

	if err = e.waitHTTP(ctx, jobID, repo, targetName, "post-wait-http", target.PostWaitHTTP, postWaitBaselines); err != nil {
		return err
	}
	if err = e.runHTTPActions(ctx, jobID, repo, targetName, "post-http", target.PostHTTP); err != nil {
		return err
	}

	return nil
}

func (e *Engine) executeGitCompose(ctx context.Context, jobID, repo, targetName string, target config.Target, host config.Host, cwd string, changedPaths, preComposeServices []string, span trace.Span) error {
	kind, selected, err := planComposeReconcile(target, changedPaths)
	if err != nil {
		return fmt.Errorf("target %s: %w", targetName, err)
	}

	composeServices, err := e.listComposeServices(ctx, jobID, repo, targetName, target, host, cwd, "compose config services")
	if err != nil {
		return fmt.Errorf("target %s: list compose services: %w", targetName, err)
	}
	allowed := uniqueSorted(target.AllowedServices)

	var desired, removed []string
	removeOrphans := false

	switch kind {
	case composeReconcileTopology:
		desired = intersectServices(composeServices, allowed)
		if len(desired) == 0 {
			return fmt.Errorf("target %s: no allowed services present in compose file", targetName)
		}
		removeOrphans = true

		if stale := differenceServices(allowed, composeServices); len(stale) > 0 {
			msg := "allowed_services missing from compose file (config drift): " + strings.Join(stale, ", ")
			logger.Log.WarnContext(ctx, "compose_allowlist_drift",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"stale_services", stale,
			)
			e.recordInfoStepBestEffort(ctx, jobID, repo, targetName, target.Checkout, "compose allowlist drift", msg)
		}

		removed = intersectServices(differenceServices(preComposeServices, composeServices), allowed)
		if len(removed) > 0 {
			msg := "services removed from compose (will be pruned as orphans): " + strings.Join(removed, ", ")
			logger.Log.WarnContext(ctx, "compose_services_removed",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"removed_services", removed,
			)
			e.recordInfoStepBestEffort(ctx, jobID, repo, targetName, target.Checkout, "compose removed", msg)
		}

	case composeReconcileApply:
		desired = intersectServices(selected, composeServices)
		if len(desired) == 0 {
			return fmt.Errorf("target %s: selected services %v are not defined in compose file", targetName, selected)
		}
		if missing := differenceServices(selected, composeServices); len(missing) > 0 {
			msg := "selected services missing from compose file: " + strings.Join(missing, ", ")
			logger.Log.WarnContext(ctx, "compose_selection_drift",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"missing_services", missing,
			)
			e.recordInfoStepBestEffort(ctx, jobID, repo, targetName, target.Checkout, "compose selection drift", msg)
		}

	default:
		return fmt.Errorf("target %s: unknown compose reconcile kind %d", targetName, kind)
	}

	var overrideFile string
	if builds := imageBuildsForServices(target.ImageBuilds, desired); len(builds) > 0 {
		pins, err := e.buildComposeImages(ctx, jobID, repo, targetName, target, host, cwd, builds)
		if err != nil {
			return err
		}
		path, cleanup, err := e.writeComposeImageOverride(ctx, jobID, repo, targetName, target, host, cwd, pins)
		defer cleanup()
		if err != nil {
			return err
		}
		overrideFile = path
	}

	pull := kind == composeReconcileApply && slices.Contains(desired, "telegram-agent")
	command := composeUpCommand(target.ComposeFile, overrideFile, desired, removeOrphans, pull)
	span.SetAttributes(
		attribute.String("compose.reconcile", kind.String()),
		attribute.StringSlice("compose.services", desired),
	)
	if len(removed) > 0 {
		span.SetAttributes(attribute.StringSlice("compose.removed", removed))
	}
	logger.Log.InfoContext(ctx, "compose_reconcile",
		"module", "deploy",
		"job_id", jobID,
		"repo", repo,
		"target", targetName,
		"kind", kind.String(),
		"services", desired,
		"removed_services", removed,
		"remove_orphans", removeOrphans,
		"command", command,
	)

	if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "compose up", host, cwd, command); err != nil {
		return err
	}
	return nil
}

func (e *Engine) listComposeServices(ctx context.Context, jobID, repo, targetName string, target config.Target, host config.Host, cwd, stepName string) ([]string, error) {
	command := composeConfigServicesCommand(target.ComposeFile)
	output, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, stepName, host, cwd, command)
	if err != nil {
		return nil, err
	}
	services := parseComposeServices(output)
	if len(services) == 0 {
		return nil, fmt.Errorf("compose config --services returned no services")
	}
	return services, nil
}

func (e *Engine) recordInfoStepBestEffort(ctx context.Context, jobID, repo, targetName, checkout, stepName, message string) {
	if err := e.recordInfoStep(ctx, jobID, repo, targetName, checkout, stepName, message); err != nil {
		logger.Log.WarnContext(ctx, "compose_info_step_store_failed",
			"module", "deploy",
			"job_id", jobID,
			"repo", repo,
			"target", targetName,
			"step", stepName,
			"error", err,
		)
	}
}

func (e *Engine) recordInfoStep(ctx context.Context, jobID, repo, targetName, checkout, stepName, message string) error {
	now := time.Now().UTC()
	step := jobs.Step{
		Name:       stepName,
		Scope:      targetName,
		Command:    stepName,
		Status:     jobs.StepSucceeded,
		Output:     message,
		StartedAt:  now,
		FinishedAt: now,
	}
	_, err := e.store.Update(ctx, jobID, func(job *jobs.Job) error {
		job.Steps = append(job.Steps, step)
		job.Message = message
		return nil
	})
	if err != nil {
		return err
	}
	logger.Log.InfoContext(ctx, "deployment_step_completed",
		"module", "deploy",
		"job_id", jobID,
		"repo", repo,
		"scope", targetName,
		"target", targetName,
		"checkout", checkout,
		"step", stepName,
		"status", string(step.Status),
		"output", message,
	)
	return nil
}

func (e *Engine) runFileSync(ctx context.Context, jobID, repo, targetName, checkout string, host config.Host, workdir string, files []config.FileSync) error {
	for _, file := range files {
		copyCommand := fmt.Sprintf("cp %s %s", shellQuote(file.Source), shellQuote(file.Destination))
		if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, checkout, "copy file", host, workdir, copyCommand); err != nil {
			return err
		}
		if strings.TrimSpace(file.Mode) != "" {
			chmodCommand := fmt.Sprintf("chmod %s %s", shellQuote(file.Mode), shellQuote(file.Destination))
			if _, err := e.runStep(ctx, jobID, repo, targetName, targetName, checkout, "chmod file", host, workdir, chmodCommand); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) runHTTPActions(ctx context.Context, jobID, repo, targetName, phase string, actions []config.HTTPAction) error {
	for _, action := range actions {
		stepName := strings.TrimSpace(action.Name)
		if stepName == "" {
			stepName = phase
		}
		if _, err := e.runHTTPAction(ctx, jobID, repo, targetName, stepName, action); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) runHTTPAction(ctx context.Context, jobID, repo, targetName, stepName string, action config.HTTPAction) (string, error) {
	ctx, span := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.http_action")
	defer span.End()

	method := strings.ToUpper(strings.TrimSpace(action.Method))
	if method == "" {
		method = http.MethodGet
	}
	expectedStatus := action.ExpectedStatus
	if expectedStatus == 0 {
		expectedStatus = http.StatusOK
	}
	timeout := secondsOrDefault(action.TimeoutSeconds, 10)

	command := fmt.Sprintf("%s %s", method, action.URL)
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("step.scope", targetName),
		attribute.String("step.name", stepName),
		attribute.String("http.method", method),
		attribute.String("url.full", action.URL),
		attribute.Int("http.response.expected_status_code", expectedStatus),
	)

	startedAt := time.Now().UTC()
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, action.URL, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		finishedAt := time.Now().UTC()
		output := err.Error()
		if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
			return output, updateErr
		}
		return output, fmt.Errorf("%s on %s failed: command=%q: error=%w", stepName, targetName, command, err)
	}
	otel.GetTextMapPropagator().Inject(reqCtx, propagation.HeaderCarrier(req.Header))

	client := e.http
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	finishedAt := time.Now().UTC()
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		output := err.Error()
		if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
			return output, updateErr
		}
		return output, fmt.Errorf("%s on %s failed: command=%q: error=%w", stepName, targetName, command, err)
	}
	defer resp.Body.Close()

	body := readLimitedBody(resp.Body)
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	output := strings.TrimSpace(fmt.Sprintf("status=%d\n%s", resp.StatusCode, body))
	status := jobs.StepSucceeded
	if resp.StatusCode != expectedStatus {
		status = jobs.StepFailed
	}
	if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, status, output, startedAt, finishedAt); updateErr != nil {
		return output, updateErr
	}
	if status == jobs.StepFailed {
		err := fmt.Errorf("expected_status=%d actual_status=%d", expectedStatus, resp.StatusCode)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return output, fmt.Errorf("%s on %s failed: command=%q: expected_status=%d actual_status=%d output=%q", stepName, targetName, command, expectedStatus, resp.StatusCode, summarizeOutput(output, maxFailureOutputLength))
	}
	span.SetStatus(codes.Ok, "")
	return output, nil
}

// waitHTTP runs each wait in order. baselines, when non-nil, is aligned with
// waits and holds the pre-deploy value of each wait's expect_json_changed field.
func (e *Engine) waitHTTP(ctx context.Context, jobID, repo, targetName, phase string, waits []config.HTTPWait, baselines []string) error {
	for i, wait := range waits {
		stepName := strings.TrimSpace(wait.Name)
		if stepName == "" {
			stepName = phase
		}
		baseline := ""
		if i < len(baselines) {
			baseline = baselines[i]
		}
		if _, err := e.waitHTTPCheck(ctx, jobID, repo, targetName, stepName, wait, baseline); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) waitHTTPCheck(ctx context.Context, jobID, repo, targetName, stepName string, wait config.HTTPWait, baseline string) (string, error) {
	ctx, span := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.http_wait")
	defer span.End()

	method := strings.ToUpper(strings.TrimSpace(wait.Method))
	if method == "" {
		method = http.MethodGet
	}
	expectedStatus := wait.ExpectedStatus
	if expectedStatus == 0 {
		expectedStatus = http.StatusOK
	}
	timeout := secondsOrDefault(wait.TimeoutSeconds, 600)
	interval := secondsOrDefault(wait.IntervalSeconds, 5)
	requestTimeout := secondsOrDefault(wait.RequestTimeoutSec, 10)

	command := fmt.Sprintf("wait %s %s", method, wait.URL)
	changedField := strings.TrimSpace(wait.ExpectJSONChanged)
	if changedField != "" {
		command += fmt.Sprintf(" until %s != %q", changedField, baseline)
	}
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("step.scope", targetName),
		attribute.String("step.name", stepName),
		attribute.String("http.method", method),
		attribute.String("url.full", wait.URL),
		attribute.Int("http.response.expected_status_code", expectedStatus),
		attribute.String("wait.expect_json_bool", wait.ExpectJSONBool),
	)

	startedAt := time.Now().UTC()
	deadline := time.Now().Add(timeout)
	attempts := 0
	var lastOutput string

	for {
		attempts++
		output, ok := e.checkHTTPWaitOnce(ctx, method, wait.URL, expectedStatus, wait.ExpectJSONBool, changedField, baseline, requestTimeout)
		lastOutput = output
		if ok {
			finishedAt := time.Now().UTC()
			output = fmt.Sprintf("attempts=%d\n%s", attempts, output)
			if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, jobs.StepSucceeded, output, startedAt, finishedAt); updateErr != nil {
				return output, updateErr
			}
			span.SetAttributes(attribute.Int("wait.attempts", attempts))
			span.SetStatus(codes.Ok, "")
			return output, nil
		}

		if time.Now().Add(interval).After(deadline) {
			break
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			finishedAt := time.Now().UTC()
			output := fmt.Sprintf("attempts=%d\n%s\ncontext error: %v", attempts, lastOutput, ctx.Err())
			if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
				return output, updateErr
			}
			span.SetAttributes(attribute.Int("wait.attempts", attempts))
			span.RecordError(ctx.Err())
			span.SetStatus(codes.Error, ctx.Err().Error())
			return output, fmt.Errorf("%s on %s failed: command=%q: error=%w", stepName, targetName, command, ctx.Err())
		case <-timer.C:
		}
	}

	finishedAt := time.Now().UTC()
	output := fmt.Sprintf("attempts=%d\n%s", attempts, lastOutput)
	if updateErr := e.recordLocalStep(ctx, jobID, repo, targetName, targetName, "", stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
		return output, updateErr
	}
	err := fmt.Errorf("timed out after %s", timeout)
	span.SetAttributes(attribute.Int("wait.attempts", attempts))
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	return output, fmt.Errorf("%s on %s timed out after %s: command=%q output=%q", stepName, targetName, timeout, command, summarizeOutput(output, maxFailureOutputLength))
}

func (e *Engine) checkHTTPWaitOnce(ctx context.Context, method, url string, expectedStatus int, expectJSONBool, changedField, baseline string, requestTimeout time.Duration) (string, bool) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, url, nil)
	if err != nil {
		return "request error: " + err.Error(), false
	}
	otel.GetTextMapPropagator().Inject(reqCtx, propagation.HeaderCarrier(req.Header))
	client := e.http
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "request error: " + err.Error(), false
	}
	defer resp.Body.Close()

	body := readLimitedBody(resp.Body)
	output := strings.TrimSpace(fmt.Sprintf("status=%d\n%s", resp.StatusCode, body))
	if resp.StatusCode != expectedStatus {
		return output, false
	}
	if strings.TrimSpace(expectJSONBool) == "" && changedField == "" {
		return output, true
	}

	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return output + "\njson error: " + err.Error(), false
	}
	if strings.TrimSpace(expectJSONBool) != "" {
		value, ok := payload[expectJSONBool].(bool)
		if !ok || !value {
			return output, false
		}
	}
	if changedField != "" {
		current := jsonFieldString(payload, changedField)
		if current == "" {
			return output + fmt.Sprintf("\n%s missing from response", changedField), false
		}
		if current == baseline {
			return output + fmt.Sprintf("\n%s unchanged (%q): the pre-deploy instance is still answering", changedField, baseline), false
		}
		return output + fmt.Sprintf("\n%s changed from %q to %q", changedField, baseline, current), true
	}
	return output, true
}

func (e *Engine) runServiceStop(ctx context.Context, jobID, repo, targetName string, target config.Target, host config.Host) error {
	stopCmd := strings.TrimSpace(target.ServiceControl.Stop)
	service := strings.TrimSpace(target.Service)
	recovery := target.ServiceControl.StopRecovery

	_, err := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "service stop", host, target.Workdir, stopCmd)
	if err == nil {
		observability.RecordServiceStop(ctx, repo, targetName, service, "clean")
		return nil
	}

	if !recovery.Enabled {
		observability.RecordServiceStop(ctx, repo, targetName, service, "failed")
		return err
	}

	maxAttempts := recovery.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	// SleepSeconds is defaulted in config; 0 is allowed (immediate retry / tests).
	sleep := time.Duration(recovery.SleepSeconds) * time.Second
	restartCmd := strings.TrimSpace(recovery.Restart)

	firstErr := err
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		logger.Log.WarnContext(ctx, "deployment_service_stop_recovery",
			"module", "deploy",
			"job_id", jobID,
			"repo", repo,
			"target", targetName,
			"service", service,
			"attempt", attempt,
			"max_attempts", maxAttempts,
			"sleep_seconds", int(sleep.Seconds()),
			"error", firstErr,
		)

		if _, restartErr := e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "service restart", host, target.Workdir, restartCmd); restartErr != nil {
			logger.Log.WarnContext(ctx, "deployment_service_stop_recovery_restart_failed",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"service", service,
				"attempt", attempt,
				"error", restartErr,
			)
		}

		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			observability.RecordServiceStop(ctx, repo, targetName, service, "failed")
			return ctx.Err()
		case <-timer.C:
		}

		_, err = e.runStep(ctx, jobID, repo, targetName, targetName, target.Checkout, "service stop", host, target.Workdir, stopCmd)
		if err == nil {
			observability.RecordServiceStop(ctx, repo, targetName, service, "recovered")
			logger.Log.WarnContext(ctx, "deployment_service_stop_recovered",
				"module", "deploy",
				"job_id", jobID,
				"repo", repo,
				"target", targetName,
				"service", service,
				"attempt", attempt,
				"first_error", firstErr,
			)
			return nil
		}
		firstErr = err
	}

	observability.RecordServiceStop(ctx, repo, targetName, service, "failed")
	logger.Log.ErrorContext(ctx, "deployment_service_stop_recovery_failed",
		"module", "deploy",
		"job_id", jobID,
		"repo", repo,
		"target", targetName,
		"service", service,
		"attempts", maxAttempts,
		"error", err,
	)
	return err
}

func (e *Engine) recordLocalStep(ctx context.Context, jobID, repo, scope, target, checkout, stepName, command string, status jobs.StepStatus, output string, startedAt, finishedAt time.Time) error {
	step := jobs.Step{
		Name:       stepName,
		Scope:      scope,
		Command:    command,
		Status:     status,
		Output:     strings.TrimSpace(output),
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
	_, updateErr := e.store.Update(ctx, jobID, func(job *jobs.Job) error {
		job.Steps = append(job.Steps, step)
		if status == jobs.StepFailed {
			job.Message = fmt.Sprintf("%s failed", stepName)
		} else {
			job.Message = fmt.Sprintf("%s completed", stepName)
		}
		return nil
	})
	if updateErr != nil {
		return updateErr
	}
	observability.RecordStepCompleted(ctx, repo, scope, target, checkout, stepName, string(status), startedAt, finishedAt)
	duration := finishedAt.Sub(startedAt)
	if status == jobs.StepFailed {
		logger.Log.ErrorContext(ctx, "deployment_step_failed",
			"module", "deploy",
			"job_id", jobID,
			"repo", repo,
			"scope", scope,
			"target", target,
			"checkout", checkout,
			"step", stepName,
			"command", command,
			"output", summarizeOutput(output, maxFailureOutputLength),
			"duration", duration,
		)
	} else {
		logger.Log.InfoContext(ctx, "deployment_step_completed",
			"module", "deploy",
			"job_id", jobID,
			"scope", scope,
			"target", target,
			"checkout", checkout,
			"step", stepName,
			"status", string(status),
			"duration", duration,
		)
	}
	return nil
}

func readLimitedBody(body io.Reader) string {
	payload, err := io.ReadAll(io.LimitReader(body, 8192))
	if err != nil {
		return "read body error: " + err.Error()
	}
	return string(payload)
}

func secondsOrDefault(value int, fallback int) time.Duration {
	if value <= 0 {
		value = fallback
	}
	return time.Duration(value) * time.Second
}

func (e *Engine) runStep(ctx context.Context, jobID, repo, scope, target, checkout, stepName string, host config.Host, workdir, command string) (string, error) {
	ctx, span := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.step")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("step.scope", scope),
		attribute.String("step.name", stepName),
		attribute.String("host.address", host.Address),
		attribute.String("host.user", host.User),
		attribute.String("workdir", workdir),
	)

	startedAt := time.Now().UTC()
	output, err := e.remote.Run(ctx, host, workdir, command)
	finishedAt := time.Now().UTC()

	step := jobs.Step{
		Name:       stepName,
		Scope:      scope,
		Command:    command,
		Status:     jobs.StepSucceeded,
		Output:     strings.TrimSpace(output),
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
	if err != nil {
		step.Status = jobs.StepFailed
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		if output == "" {
			step.Output = err.Error()
		} else {
			step.Output = strings.TrimSpace(output) + "\n" + err.Error()
		}
	}

	_, updateErr := e.store.Update(ctx, jobID, func(job *jobs.Job) error {
		job.Steps = append(job.Steps, step)
		if err != nil {
			job.Message = fmt.Sprintf("%s failed", stepName)
		} else {
			job.Message = fmt.Sprintf("%s completed", stepName)
		}
		return nil
	})
	if updateErr != nil {
		span.RecordError(updateErr)
		span.SetStatus(codes.Error, updateErr.Error())
		logger.Log.ErrorContext(ctx, "deployment_step_store_failed",
			"module", "deploy",
			"job_id", jobID,
			"scope", scope,
			"target", target,
			"step", stepName,
			"error", updateErr,
		)
		return output, updateErr
	}
	observability.RecordStepCompleted(ctx, repo, scope, target, checkout, stepName, string(step.Status), startedAt, finishedAt)
	duration := finishedAt.Sub(startedAt)
	if err != nil {
		outputSummary := summarizeOutput(output, maxFailureOutputLength)
		logger.Log.ErrorContext(ctx, "deployment_step_failed",
			"module", "deploy",
			"job_id", jobID,
			"repo", repo,
			"scope", scope,
			"target", target,
			"checkout", checkout,
			"step", stepName,
			"host", host.Address,
			"user", host.User,
			"workdir", workdir,
			"command", command,
			"output", outputSummary,
			"duration", duration,
			"error", err,
		)
		return output, stepFailureError(stepName, scope, host, workdir, command, outputSummary, err)
	}

	logger.Log.InfoContext(ctx, "deployment_step_completed",
		"module", "deploy",
		"job_id", jobID,
		"repo", repo,
		"scope", scope,
		"target", target,
		"checkout", checkout,
		"step", stepName,
		"status", string(step.Status),
		"duration", duration,
	)
	return output, nil
}

func stepFailureError(stepName, scope string, host config.Host, workdir, command, output string, err error) error {
	parts := []string{
		fmt.Sprintf("%s on %s failed", stepName, scope),
		fmt.Sprintf("host=%s@%s", host.User, host.Address),
	}
	if strings.TrimSpace(workdir) != "" {
		parts = append(parts, fmt.Sprintf("workdir=%q", workdir))
	}
	parts = append(parts, fmt.Sprintf("command=%q", command))
	if output != "" {
		parts = append(parts, fmt.Sprintf("output=%q", output))
	}

	return fmt.Errorf("%s: error=%w", strings.Join(parts, ": "), err)
}

func summarizeOutput(output string, limit int) string {
	output = strings.TrimSpace(output)
	if limit <= 0 || len(output) <= limit {
		return output
	}

	omitted := len(output) - limit
	return fmt.Sprintf("[truncated %d bytes]\n%s", omitted, output[len(output)-limit:])
}

func targetsForCheckout(cfg *config.Config, allTargets []string, checkoutName string) []string {
	var filtered []string
	for _, targetName := range allTargets {
		target := cfg.Targets[targetName]
		if target.Checkout == checkoutName {
			filtered = append(filtered, targetName)
		}
	}
	sort.Strings(filtered)
	return filtered
}

type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newKeyedLocks() *keyedLocks {
	return &keyedLocks{locks: map[string]*sync.Mutex{}}
}

func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	lock, ok := k.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		k.locks[key] = lock
	}
	k.mu.Unlock()

	lock.Lock()
	return lock.Unlock
}

func (e *Engine) acquireLock(ctx context.Context, key, lockType, name string) func() {
	waitStart := time.Now()
	unlock := e.locks.lock(key)
	wait := time.Since(waitStart)

	observability.RecordLockWait(ctx, lockType, name, wait)
	if wait <= 0 {
		return unlock
	}

	lockCtx, lockSpan := otel.Tracer(observability.TracerDeploy).Start(ctx, "deploy.lock.wait")
	lockSpan.SetAttributes(
		attribute.String("lock.key", key),
		attribute.String("lock.type", lockType),
		attribute.String("lock.name", name),
		attribute.Float64("lock.wait_ms", float64(wait.Milliseconds())),
	)
	lockSpan.End()

	logger.Log.InfoContext(lockCtx, "deployment_lock_acquired",
		"module", "deploy",
		"lock_key", key,
		"lock_type", lockType,
		"lock_name", name,
		"wait", wait,
	)
	return unlock
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
