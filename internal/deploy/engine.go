package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.uber.org/zap"

	"zino-ci/internal/config"
	"zino-ci/internal/jobs"
	"zino-ci/internal/notify"
	"zino-ci/internal/observability"
	"zino-ci/internal/planner"
)

const maxFailureOutputLength = 4000

type Engine struct {
	runtime *config.Runtime
	store   *jobs.Store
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

func NewEngine(runtime *config.Runtime, store *jobs.Store, remote RemoteRunner) *Engine {
	return &Engine{
		runtime: runtime,
		store:   store,
		remote:  remote,
		http:    &http.Client{Timeout: 10 * time.Second},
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
	traceCtx, span := otel.Tracer("zino-ci/deploy").Start(parent, "deploy.job")
	defer span.End()
	span.SetAttributes(
		attribute.String("job.id", jobID),
		attribute.String("repo.name", plan.RepoName),
		attribute.String("git.ref", plan.Ref),
		attribute.Int("target.count", len(plan.Targets)),
		attribute.Int("checkout.count", len(plan.Checkouts)),
	)

	ctx, cancel := context.WithTimeout(traceCtx, e.timeout)
	defer cancel()

	startedAt := time.Now().UTC()
	if _, err := e.store.Update(jobID, func(job *jobs.Job) error {
		job.Status = jobs.StatusRunning
		job.Message = "execution started"
		job.ExecutionStartedAt = startedAt
		return nil
	}); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return
	}
	observability.RecordJobStarted(ctx, plan.RepoName, plan.Ref, plan.Targets)
	observability.L().Info("deployment_job_started",
		zap.Any("context", ctx),
		zap.String("job_id", jobID),
		zap.String("repo", plan.RepoName),
		zap.String("ref", plan.Ref),
		zap.Strings("targets", plan.Targets),
	)

	if err := e.execute(ctx, jobID, plan, cfg); err != nil {
		_, _ = e.store.Update(jobID, func(job *jobs.Job) error {
			job.Status = jobs.StatusFailed
			job.Message = err.Error()
			job.ExecutionEndedAt = time.Now().UTC()
			return nil
		})
		observability.RecordJobCompleted(ctx, plan.RepoName, plan.Ref, string(jobs.StatusFailed), plan.Targets, startedAt)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		observability.L().Error("deployment_job_failed",
			zap.Any("context", ctx),
			zap.String("job_id", jobID),
			zap.String("repo", plan.RepoName),
			zap.String("ref", plan.Ref),
			zap.Strings("targets", plan.Targets),
			zap.Error(err),
		)
		emailCtx, cancelEmail := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelEmail()
		if emailErr := notify.SendDeploymentFailure(emailCtx, cfg.Email, jobID, plan.RepoName, plan.Ref, err.Error(), plan.Targets); emailErr != nil {
			observability.L().Error("deployment_failure_email_failed",
				zap.Any("context", ctx),
				zap.String("job_id", jobID),
				zap.Error(emailErr),
			)
		}
		return
	}

	_, _ = e.store.Update(jobID, func(job *jobs.Job) error {
		job.Status = jobs.StatusSucceeded
		job.Message = "deployment completed"
		job.ExecutionEndedAt = time.Now().UTC()
		return nil
	})
	observability.RecordJobCompleted(ctx, plan.RepoName, plan.Ref, string(jobs.StatusSucceeded), plan.Targets, startedAt)
	observability.L().Info("deployment_job_succeeded",
		zap.Any("context", ctx),
		zap.String("job_id", jobID),
		zap.String("repo", plan.RepoName),
		zap.String("ref", plan.Ref),
		zap.Strings("targets", plan.Targets),
	)
}

func (e *Engine) execute(ctx context.Context, jobID string, plan planner.Plan, cfg *config.Config) error {
	for _, checkoutName := range plan.Checkouts {
		checkout := cfg.Checkouts[checkoutName]
		host := cfg.Hosts[checkout.Host]

		unlockCheckout := e.locks.lock("checkout:" + checkoutName)
		if checkout.RequiresSync() {
			if err := e.syncCheckout(ctx, jobID, checkoutName, host, checkout.Cwd, plan.Ref); err != nil {
				unlockCheckout()
				return err
			}
		}

		for _, targetName := range targetsForCheckout(cfg, plan.Targets, checkoutName) {
			unlockTarget := e.locks.lock("target:" + targetName)
			if err := e.executeTarget(ctx, jobID, targetName, cfg); err != nil {
				unlockTarget()
				unlockCheckout()
				return err
			}
			unlockTarget()
		}

		unlockCheckout()
	}

	return nil
}

func (e *Engine) syncCheckout(ctx context.Context, jobID, checkoutName string, host config.Host, cwd, ref string) error {
	steps := []struct {
		name    string
		command string
	}{
		{name: "git fetch", command: "git fetch --all --prune"},
		{name: "git checkout", command: fmt.Sprintf("git checkout %s", shellQuote(ref))},
		{name: "git reset", command: fmt.Sprintf("git reset --hard origin/%s", shellQuote(ref))},
		{name: "git rev-parse", command: "git rev-parse HEAD"},
	}

	for _, step := range steps {
		if _, err := e.runStep(ctx, jobID, checkoutName, step.name, host, cwd, step.command); err != nil {
			return fmt.Errorf("checkout %s: %w", checkoutName, err)
		}
	}

	return nil
}

func (e *Engine) executeTarget(ctx context.Context, jobID, targetName string, cfg *config.Config) error {
	target := cfg.Targets[targetName]
	checkout := cfg.Checkouts[target.Checkout]
	host := cfg.Hosts[checkout.Host]

	if err := e.runHTTPActions(ctx, jobID, targetName, "pre-http", target.PreHTTP); err != nil {
		return err
	}
	if err := e.waitHTTP(ctx, jobID, targetName, "pre-wait-http", target.PreWaitHTTP); err != nil {
		return err
	}

	switch target.Executor {
	case "docker-compose":
		for _, command := range target.Steps {
			if _, err := e.runStep(ctx, jobID, targetName, "docker-compose", host, target.Workdir, command); err != nil {
				return err
			}
		}
	case "openrc-build":
		for _, command := range target.BuildSteps {
			if _, err := e.runStep(ctx, jobID, targetName, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		for _, command := range target.DeploySteps {
			if _, err := e.runStep(ctx, jobID, targetName, "deploy", host, target.Workdir, command); err != nil {
				return err
			}
		}
	case "systemd-build":
		for _, command := range target.BuildSteps {
			if _, err := e.runStep(ctx, jobID, targetName, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		if _, err := e.runStep(ctx, jobID, targetName, "service stop", host, target.Workdir, target.ServiceControl.Stop); err != nil {
			return err
		}
		for _, command := range target.DeploySteps {
			if _, err := e.runStep(ctx, jobID, targetName, "deploy", host, target.Workdir, command); err != nil {
				return err
			}
		}
		if _, err := e.runStep(ctx, jobID, targetName, "service start", host, target.Workdir, target.ServiceControl.Start); err != nil {
			return err
		}
	case "file-sync":
		if err := e.runFileSync(ctx, jobID, targetName, host, target.Workdir, target.Files); err != nil {
			return err
		}
	case "build-sync":
		for _, command := range target.BuildSteps {
			if _, err := e.runStep(ctx, jobID, targetName, "build", host, target.Workdir, command); err != nil {
				return err
			}
		}
		if err := e.runFileSync(ctx, jobID, targetName, host, target.Workdir, target.Files); err != nil {
			return err
		}
	case "nginx-git":
		if _, err := e.runStep(ctx, jobID, targetName, "nginx test", host, checkout.Cwd, target.ConfigTestCommand); err != nil {
			return err
		}
		if _, err := e.runStep(ctx, jobID, targetName, "nginx reload", host, checkout.Cwd, target.ReloadCommand); err != nil {
			return err
		}
	case "git-compose":
		services := strings.Join(target.AllowedServices, " ")
		command := fmt.Sprintf("docker compose -f %s up -d %s", shellQuote(target.ComposeFile), services)
		if _, err := e.runStep(ctx, jobID, targetName, "compose up", host, checkout.Cwd, command); err != nil {
			return err
		}
	default:
		return fmt.Errorf("target %s: executor %s is not implemented", targetName, target.Executor)
	}

	if err := e.waitHTTP(ctx, jobID, targetName, "post-wait-http", target.PostWaitHTTP); err != nil {
		return err
	}
	if err := e.runHTTPActions(ctx, jobID, targetName, "post-http", target.PostHTTP); err != nil {
		return err
	}

	return nil
}

func (e *Engine) runFileSync(ctx context.Context, jobID, targetName string, host config.Host, workdir string, files []config.FileSync) error {
	for _, file := range files {
		copyCommand := fmt.Sprintf("cp %s %s", shellQuote(file.Source), shellQuote(file.Destination))
		if _, err := e.runStep(ctx, jobID, targetName, "copy file", host, workdir, copyCommand); err != nil {
			return err
		}
		if strings.TrimSpace(file.Mode) != "" {
			chmodCommand := fmt.Sprintf("chmod %s %s", shellQuote(file.Mode), shellQuote(file.Destination))
			if _, err := e.runStep(ctx, jobID, targetName, "chmod file", host, workdir, chmodCommand); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *Engine) runHTTPActions(ctx context.Context, jobID, targetName, phase string, actions []config.HTTPAction) error {
	for _, action := range actions {
		stepName := strings.TrimSpace(action.Name)
		if stepName == "" {
			stepName = phase
		}
		if _, err := e.runHTTPAction(ctx, jobID, targetName, stepName, action); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) runHTTPAction(ctx context.Context, jobID, targetName, stepName string, action config.HTTPAction) (string, error) {
	ctx, span := otel.Tracer("zino-ci/deploy").Start(ctx, "deploy.http_action")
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
		if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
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
		if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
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
	if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, status, output, startedAt, finishedAt); updateErr != nil {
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

func (e *Engine) waitHTTP(ctx context.Context, jobID, targetName, phase string, waits []config.HTTPWait) error {
	for _, wait := range waits {
		stepName := strings.TrimSpace(wait.Name)
		if stepName == "" {
			stepName = phase
		}
		if _, err := e.waitHTTPCheck(ctx, jobID, targetName, stepName, wait); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) waitHTTPCheck(ctx context.Context, jobID, targetName, stepName string, wait config.HTTPWait) (string, error) {
	ctx, span := otel.Tracer("zino-ci/deploy").Start(ctx, "deploy.http_wait")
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
		output, ok := e.checkHTTPWaitOnce(ctx, method, wait.URL, expectedStatus, wait.ExpectJSONBool, requestTimeout)
		lastOutput = output
		if ok {
			finishedAt := time.Now().UTC()
			output = fmt.Sprintf("attempts=%d\n%s", attempts, output)
			if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, jobs.StepSucceeded, output, startedAt, finishedAt); updateErr != nil {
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
			if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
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
	if updateErr := e.recordLocalStep(ctx, jobID, targetName, stepName, command, jobs.StepFailed, output, startedAt, finishedAt); updateErr != nil {
		return output, updateErr
	}
	err := fmt.Errorf("timed out after %s", timeout)
	span.SetAttributes(attribute.Int("wait.attempts", attempts))
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
	return output, fmt.Errorf("%s on %s timed out after %s: command=%q output=%q", stepName, targetName, timeout, command, summarizeOutput(output, maxFailureOutputLength))
}

func (e *Engine) checkHTTPWaitOnce(ctx context.Context, method, url string, expectedStatus int, expectJSONBool string, requestTimeout time.Duration) (string, bool) {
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
	if strings.TrimSpace(expectJSONBool) == "" {
		return output, true
	}

	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		return output + "\njson error: " + err.Error(), false
	}
	value, ok := payload[expectJSONBool].(bool)
	if !ok || !value {
		return output, false
	}
	return output, true
}

func (e *Engine) recordLocalStep(ctx context.Context, jobID, scope, stepName, command string, status jobs.StepStatus, output string, startedAt, finishedAt time.Time) error {
	step := jobs.Step{
		Name:       stepName,
		Scope:      scope,
		Command:    command,
		Status:     status,
		Output:     strings.TrimSpace(output),
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
	}
	_, updateErr := e.store.Update(jobID, func(job *jobs.Job) error {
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
	observability.RecordStepCompleted(ctx, scope, stepName, string(status), startedAt, finishedAt)
	duration := finishedAt.Sub(startedAt)
	if status == jobs.StepFailed {
		observability.L().Error("deployment_step_failed",
			zap.Any("context", ctx),
			zap.String("job_id", jobID),
			zap.String("scope", scope),
			zap.String("step", stepName),
			zap.String("command", command),
			zap.String("output", summarizeOutput(output, maxFailureOutputLength)),
			zap.Duration("duration", duration),
		)
	} else {
		observability.L().Info("deployment_step_completed",
			zap.Any("context", ctx),
			zap.String("job_id", jobID),
			zap.String("scope", scope),
			zap.String("step", stepName),
			zap.String("status", string(status)),
			zap.Duration("duration", duration),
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

func (e *Engine) runStep(ctx context.Context, jobID, scope, stepName string, host config.Host, workdir, command string) (string, error) {
	ctx, span := otel.Tracer("zino-ci/deploy").Start(ctx, "deploy.step")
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

	_, updateErr := e.store.Update(jobID, func(job *jobs.Job) error {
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
		return output, updateErr
	}
	observability.RecordStepCompleted(ctx, scope, stepName, string(step.Status), startedAt, finishedAt)
	observability.L().Info("deployment_step_completed",
		zap.Any("context", ctx),
		zap.String("job_id", jobID),
		zap.String("scope", scope),
		zap.String("step", stepName),
		zap.String("status", string(step.Status)),
		zap.Duration("duration", finishedAt.Sub(startedAt)),
	)
	if err != nil {
		outputSummary := summarizeOutput(output, maxFailureOutputLength)
		observability.L().Error("deployment_step_failed",
			zap.Any("context", ctx),
			zap.String("job_id", jobID),
			zap.String("scope", scope),
			zap.String("step", stepName),
			zap.String("host", host.Address),
			zap.String("user", host.User),
			zap.String("workdir", workdir),
			zap.String("command", command),
			zap.String("output", outputSummary),
			zap.Duration("duration", finishedAt.Sub(startedAt)),
			zap.Error(err),
		)
		return output, stepFailureError(stepName, scope, host, workdir, command, outputSummary, err)
	}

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

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
