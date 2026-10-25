// Copied from zinohub/internal/observability @ dbdf16fcdbc31f2db4dc1c2be735a1706bd70aba. Port changes upstream and copy; do not edit in place.
package observability

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	metricsOnce sync.Once

	webhookRequests  metric.Int64Counter
	jobsStarted      metric.Int64Counter
	jobsCompleted    metric.Int64Counter
	jobsTerminal     metric.Int64Counter
	jobDuration      metric.Float64Histogram
	stepsCompleted   metric.Int64Counter
	stepDuration     metric.Float64Histogram
	targetsCompleted metric.Int64Counter
	targetDuration   metric.Float64Histogram
	lockWait         metric.Float64Histogram
	serviceStops     metric.Int64Counter
	activeJobsGauge  metric.Int64ObservableGauge

	activeJobs atomic.Int64
)

// Second-scale buckets (OTel defaults start at 5s and make p95 stick near 4.75s).
var (
	deployDurationBuckets = []float64{1, 2.5, 5, 10, 15, 20, 30, 45, 60, 90, 120, 180, 300, 600}
	shortDurationBuckets  = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 30, 60, 120}
)

func initMetrics() {
	metricsOnce.Do(func() {
		meter := otel.Meter(MeterName)

		webhookRequests, _ = meter.Int64Counter(
			"zino_ci_webhook_requests",
			metric.WithDescription("Webhook requests received by result."),
		)
		jobsStarted, _ = meter.Int64Counter(
			"zino_ci_jobs_started",
			metric.WithDescription("Deployment jobs started."),
		)
		jobsCompleted, _ = meter.Int64Counter(
			"zino_ci_jobs_completed",
			metric.WithDescription("Executed deployment jobs completed by status."),
		)
		jobsTerminal, _ = meter.Int64Counter(
			"zino_ci_jobs_terminal",
			metric.WithDescription("Jobs that ended without execution (rejected, no-op)."),
		)
		jobDuration, _ = meter.Float64Histogram(
			"zino_ci_job_duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Deployment job execution duration in seconds."),
			metric.WithExplicitBucketBoundaries(deployDurationBuckets...),
		)
		stepsCompleted, _ = meter.Int64Counter(
			"zino_ci_steps_completed",
			metric.WithDescription("Deployment steps completed by status."),
		)
		stepDuration, _ = meter.Float64Histogram(
			"zino_ci_step_duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Deployment step duration in seconds."),
			metric.WithExplicitBucketBoundaries(shortDurationBuckets...),
		)
		targetsCompleted, _ = meter.Int64Counter(
			"zino_ci_targets_completed",
			metric.WithDescription("Deployment targets completed by status."),
		)
		targetDuration, _ = meter.Float64Histogram(
			"zino_ci_target_duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Deployment target execution duration in seconds."),
			metric.WithExplicitBucketBoundaries(deployDurationBuckets...),
		)
		lockWait, _ = meter.Float64Histogram(
			"zino_ci_deploy_lock_wait_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Time spent waiting to acquire deploy locks."),
			metric.WithExplicitBucketBoundaries(shortDurationBuckets...),
		)
		serviceStops, _ = meter.Int64Counter(
			"zino_ci_service_stops",
			metric.WithDescription("Service stop outcomes (clean, recovered after OpenRC flake, or failed)."),
		)
		activeJobsGauge, _ = meter.Int64ObservableGauge(
			"zino_ci_active_jobs",
			metric.WithDescription("Deployment jobs currently running."),
		)

		_, _ = meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
			observer.ObserveInt64(activeJobsGauge, activeJobs.Load())
			return nil
		}, activeJobsGauge)
	})
}

func RecordWebhook(ctx context.Context, provider, repo, result string) {
	initMetrics()
	if webhookRequests == nil {
		return
	}
	webhookRequests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("repo", repo),
		attribute.String("result", result),
	))
}

func RecordJobStarted(ctx context.Context, repo string, targets []string) {
	initMetrics()
	activeJobs.Add(1)
	if jobsStarted == nil {
		return
	}
	jobsStarted.Add(ctx, 1, metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.Int("target_count", len(targets)),
	))
}

func RecordJobCompleted(ctx context.Context, repo, status string, targets []string, startedAt time.Time) {
	initMetrics()
	activeJobs.Add(-1)

	attrs := metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("status", status),
		attribute.Int("target_count", len(targets)),
	)
	if jobsCompleted != nil {
		jobsCompleted.Add(ctx, 1, attrs)
	}
	if jobDuration != nil && !startedAt.IsZero() {
		jobDuration.Record(ctx, time.Since(startedAt).Seconds(), attrs)
	}
}

func RecordJobTerminal(ctx context.Context, repo, status string, targets []string) {
	initMetrics()
	if jobsTerminal == nil {
		return
	}
	jobsTerminal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("status", status),
		attribute.Int("target_count", len(targets)),
	))
}

func RecordStepCompleted(ctx context.Context, repo, scope, target, checkout, stepName, status string, startedAt, finishedAt time.Time) {
	initMetrics()
	attrList := []attribute.KeyValue{
		attribute.String("repo", repo),
		attribute.String("scope", scope),
		attribute.String("step", stepName),
		attribute.String("status", status),
	}
	if target != "" {
		attrList = append(attrList, attribute.String("target", target))
	}
	if checkout != "" {
		attrList = append(attrList, attribute.String("checkout", checkout))
	}
	attrs := metric.WithAttributes(attrList...)
	if stepsCompleted != nil {
		stepsCompleted.Add(ctx, 1, attrs)
	}
	if stepDuration != nil && !startedAt.IsZero() && !finishedAt.IsZero() {
		stepDuration.Record(ctx, finishedAt.Sub(startedAt).Seconds(), attrs)
	}
}

func RecordTargetCompleted(ctx context.Context, repo, target, executor, status string, startedAt time.Time) {
	initMetrics()
	attrs := metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("target", target),
		attribute.String("executor", executor),
		attribute.String("status", status),
	)
	if targetsCompleted != nil {
		targetsCompleted.Add(ctx, 1, attrs)
	}
	if targetDuration != nil && !startedAt.IsZero() {
		targetDuration.Record(ctx, time.Since(startedAt).Seconds(), attrs)
	}
}

func RecordLockWait(ctx context.Context, lockType, name string, wait time.Duration) {
	initMetrics()
	if lockWait == nil || wait <= 0 {
		return
	}
	lockWait.Record(ctx, wait.Seconds(), metric.WithAttributes(
		attribute.String("lock_type", lockType),
		attribute.String("name", name),
	))
}

// RecordServiceStop records a service stop outcome.
// outcome is one of: clean, recovered, failed.
func RecordServiceStop(ctx context.Context, repo, target, service, outcome string) {
	initMetrics()
	if serviceStops == nil {
		return
	}
	serviceStops.Add(ctx, 1, metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("target", target),
		attribute.String("service", service),
		attribute.String("outcome", outcome),
	))
}
