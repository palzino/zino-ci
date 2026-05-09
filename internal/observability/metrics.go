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

	webhookRequests metric.Int64Counter
	jobsStarted     metric.Int64Counter
	jobsCompleted   metric.Int64Counter
	jobDuration     metric.Float64Histogram
	stepsCompleted  metric.Int64Counter
	stepDuration    metric.Float64Histogram
	activeJobsGauge metric.Int64ObservableGauge

	activeJobs atomic.Int64
)

func initMetrics() {
	metricsOnce.Do(func() {
		meter := otel.Meter("zino-ci")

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
			metric.WithDescription("Deployment jobs completed by status."),
		)
		jobDuration, _ = meter.Float64Histogram(
			"zino_ci_job_duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Deployment job execution duration in seconds."),
		)
		stepsCompleted, _ = meter.Int64Counter(
			"zino_ci_steps_completed",
			metric.WithDescription("Deployment steps completed by status."),
		)
		stepDuration, _ = meter.Float64Histogram(
			"zino_ci_step_duration_seconds",
			metric.WithUnit("s"),
			metric.WithDescription("Deployment step duration in seconds."),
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

func RecordWebhook(ctx context.Context, provider, repo, ref, result string) {
	initMetrics()
	if webhookRequests == nil {
		return
	}
	webhookRequests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("repo", repo),
		attribute.String("ref", ref),
		attribute.String("result", result),
	))
}

func RecordJobStarted(ctx context.Context, repo, ref string, targets []string) {
	initMetrics()
	activeJobs.Add(1)
	if jobsStarted == nil {
		return
	}
	jobsStarted.Add(ctx, 1, metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("ref", ref),
		attribute.Int("target_count", len(targets)),
	))
}

func RecordJobCompleted(ctx context.Context, repo, ref, status string, targets []string, startedAt time.Time) {
	initMetrics()
	activeJobs.Add(-1)

	attrs := metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("ref", ref),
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

func RecordJobTerminal(ctx context.Context, repo, ref, status string, targets []string) {
	initMetrics()
	if jobsCompleted == nil {
		return
	}
	jobsCompleted.Add(ctx, 1, metric.WithAttributes(
		attribute.String("repo", repo),
		attribute.String("ref", ref),
		attribute.String("status", status),
		attribute.Int("target_count", len(targets)),
	))
}

func RecordStepCompleted(ctx context.Context, scope, stepName, status string, startedAt, finishedAt time.Time) {
	initMetrics()
	attrs := metric.WithAttributes(
		attribute.String("scope", scope),
		attribute.String("step", stepName),
		attribute.String("status", status),
	)
	if stepsCompleted != nil {
		stepsCompleted.Add(ctx, 1, attrs)
	}
	if stepDuration != nil && !startedAt.IsZero() && !finishedAt.IsZero() {
		stepDuration.Record(ctx, finishedAt.Sub(startedAt).Seconds(), attrs)
	}
}
