package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"zino-ci/internal/logger"
	"zino-ci/internal/observability"
)

const (
	defaultJSONImportPath = ".data/jobs.json"
	jsonImportSuffix      = ".migrated"

	migrateOpenTimeout   = 15 * time.Second
	importReclaimTimeout = 2 * time.Minute
)

// PostgresStore persists jobs in PostgreSQL.
type PostgresStore struct {
	db *sql.DB
}

// NewStore opens an instrumented Postgres connection, migrates schema, imports
// legacy jobs.json when the table is empty, and reclaims stale in-flight jobs.
func NewStore(ctx context.Context, databaseURL string) (*PostgresStore, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	migrateCtx, cancelMigrate := context.WithTimeout(ctx, migrateOpenTimeout)
	defer cancelMigrate()
	if err := applyMigrations(migrateCtx, databaseURL); err != nil {
		return nil, err
	}

	openCtx, cancelOpen := context.WithTimeout(ctx, migrateOpenTimeout)
	defer cancelOpen()
	db, err := openDB(openCtx, databaseURL)
	if err != nil {
		return nil, err
	}

	observability.RegisterDBPoolMetrics(db)

	store := &PostgresStore{db: db}

	bootCtx, cancelBoot := context.WithTimeout(ctx, importReclaimTimeout)
	defer cancelBoot()
	if err := store.importJSONIfEmpty(bootCtx, defaultJSONImportPath); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := store.reclaimStaleJobs(bootCtx); err != nil {
		_ = db.Close()
		return nil, err
	}

	return store, nil
}

func (s *PostgresStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *PostgresStore) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("job store is closed")
	}
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	return nil
}

func (s *PostgresStore) Create(ctx context.Context, job Job) (Job, error) {
	now := time.Now().UTC()
	job.ID = newID()
	job.CreatedAt = now
	job.UpdatedAt = now
	normalizeJobSlices(&job)

	if err := s.insertJob(ctx, s.db, job); err != nil {
		return Job{}, err
	}
	return job, nil
}

func (s *PostgresStore) List(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
       changed_paths, targets, checkouts, rollout_groups, steps,
       execution_started_at, execution_ended_at, created_at, updated_at
FROM jobs
ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	defer rows.Close()

	var out []Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate jobs: %w", err)
	}
	if out == nil {
		out = []Job{}
	}
	return out, nil
}

func (s *PostgresStore) Get(ctx context.Context, id string) (Job, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
       changed_paths, targets, checkouts, rollout_groups, steps,
       execution_started_at, execution_ended_at, created_at, updated_at
FROM jobs
WHERE id = $1`, id)

	job, err := scanJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Job{}, false, nil
		}
		return Job{}, false, fmt.Errorf("get job %q: %w", id, err)
	}
	return job, true, nil
}

func (s *PostgresStore) Update(ctx context.Context, id string, mutate func(*Job) error) (Job, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, fmt.Errorf("begin update tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `
SELECT id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
       changed_paths, targets, checkouts, rollout_groups, steps,
       execution_started_at, execution_ended_at, created_at, updated_at
FROM jobs
WHERE id = $1
FOR UPDATE`, id)

	job, err := scanJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Job{}, fmt.Errorf("job %q not found", id)
		}
		return Job{}, fmt.Errorf("lock job %q: %w", id, err)
	}

	if err := mutate(&job); err != nil {
		return Job{}, err
	}
	job.UpdatedAt = time.Now().UTC()
	normalizeJobSlices(&job)

	if err := s.updateJob(ctx, tx, job); err != nil {
		return Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, fmt.Errorf("commit update: %w", err)
	}
	return job, nil
}

type queryRower interface {
	Scan(dest ...any) error
}

func scanJob(row queryRower) (Job, error) {
	var (
		job                                              Job
		before, after, message, traceparent              sql.NullString
		changedPaths, targets, checkouts, rollout, steps []byte
		execStarted, execEnded                           sql.NullTime
	)

	err := row.Scan(
		&job.ID,
		&job.Trigger,
		&job.Repo,
		&job.Ref,
		&before,
		&after,
		&job.Status,
		&message,
		&traceparent,
		&changedPaths,
		&targets,
		&checkouts,
		&rollout,
		&steps,
		&execStarted,
		&execEnded,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err != nil {
		return Job{}, err
	}

	job.Before = before.String
	job.After = after.String
	job.Message = message.String
	job.Traceparent = traceparent.String
	if execStarted.Valid {
		job.ExecutionStartedAt = execStarted.Time.UTC()
	}
	if execEnded.Valid {
		job.ExecutionEndedAt = execEnded.Time.UTC()
	}
	job.CreatedAt = job.CreatedAt.UTC()
	job.UpdatedAt = job.UpdatedAt.UTC()

	if err := json.Unmarshal(changedPaths, &job.ChangedPaths); err != nil {
		return Job{}, fmt.Errorf("decode changed_paths: %w", err)
	}
	if err := json.Unmarshal(targets, &job.Targets); err != nil {
		return Job{}, fmt.Errorf("decode targets: %w", err)
	}
	if err := json.Unmarshal(checkouts, &job.Checkouts); err != nil {
		return Job{}, fmt.Errorf("decode checkouts: %w", err)
	}
	if err := json.Unmarshal(rollout, &job.RolloutGroups); err != nil {
		return Job{}, fmt.Errorf("decode rollout_groups: %w", err)
	}
	if err := json.Unmarshal(steps, &job.Steps); err != nil {
		return Job{}, fmt.Errorf("decode steps: %w", err)
	}
	normalizeJobSlices(&job)
	return job, nil
}

type execContext interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *PostgresStore) insertJob(ctx context.Context, exec execContext, job Job) error {
	changedPaths, targets, checkouts, rollout, steps, err := marshalJobJSON(job)
	if err != nil {
		return err
	}

	_, err = exec.ExecContext(ctx, `
INSERT INTO jobs (
  id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
  changed_paths, targets, checkouts, rollout_groups, steps,
  execution_started_at, execution_ended_at, created_at, updated_at
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9,
  $10::jsonb, $11::jsonb, $12::jsonb, $13::jsonb, $14::jsonb,
  $15, $16, $17, $18
)`,
		job.ID,
		job.Trigger,
		job.Repo,
		job.Ref,
		nullString(job.Before),
		nullString(job.After),
		string(job.Status),
		nullString(job.Message),
		nullString(job.Traceparent),
		changedPaths,
		targets,
		checkouts,
		rollout,
		steps,
		nullTime(job.ExecutionStartedAt),
		nullTime(job.ExecutionEndedAt),
		job.CreatedAt,
		job.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert job: %w", err)
	}
	return nil
}

func (s *PostgresStore) updateJob(ctx context.Context, exec execContext, job Job) error {
	changedPaths, targets, checkouts, rollout, steps, err := marshalJobJSON(job)
	if err != nil {
		return err
	}

	_, err = exec.ExecContext(ctx, `
UPDATE jobs SET
  trigger = $2,
  repo = $3,
  ref = $4,
  before_sha = $5,
  after_sha = $6,
  status = $7,
  message = $8,
  traceparent = $9,
  changed_paths = $10::jsonb,
  targets = $11::jsonb,
  checkouts = $12::jsonb,
  rollout_groups = $13::jsonb,
  steps = $14::jsonb,
  execution_started_at = $15,
  execution_ended_at = $16,
  updated_at = $17
WHERE id = $1`,
		job.ID,
		job.Trigger,
		job.Repo,
		job.Ref,
		nullString(job.Before),
		nullString(job.After),
		string(job.Status),
		nullString(job.Message),
		nullString(job.Traceparent),
		changedPaths,
		targets,
		checkouts,
		rollout,
		steps,
		nullTime(job.ExecutionStartedAt),
		nullTime(job.ExecutionEndedAt),
		job.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("update job: %w", err)
	}
	return nil
}

func marshalJobJSON(job Job) (changedPaths, targets, checkouts, rollout, steps []byte, err error) {
	if changedPaths, err = json.Marshal(job.ChangedPaths); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("encode changed_paths: %w", err)
	}
	if targets, err = json.Marshal(job.Targets); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("encode targets: %w", err)
	}
	if checkouts, err = json.Marshal(job.Checkouts); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("encode checkouts: %w", err)
	}
	if rollout, err = json.Marshal(job.RolloutGroups); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("encode rollout_groups: %w", err)
	}
	if steps, err = json.Marshal(job.Steps); err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("encode steps: %w", err)
	}
	return changedPaths, targets, checkouts, rollout, steps, nil
}

func normalizeJobSlices(job *Job) {
	if job.ChangedPaths == nil {
		job.ChangedPaths = []string{}
	}
	if job.Targets == nil {
		job.Targets = []string{}
	}
	if job.Checkouts == nil {
		job.Checkouts = []string{}
	}
	if job.RolloutGroups == nil {
		job.RolloutGroups = []string{}
	}
	if job.Steps == nil {
		job.Steps = []Step{}
	}
}

func nullString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func nullTime(v time.Time) any {
	if v.IsZero() {
		return nil
	}
	return v.UTC()
}

func (s *PostgresStore) importJSONIfEmpty(ctx context.Context, path string) error {
	ctx, span := otel.Tracer(observability.TracerDB).Start(ctx, "db.import_jobs_json")
	defer span.End()

	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&count); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("count jobs: %w", err)
	}
	if count > 0 {
		span.SetAttributes(attribute.Int("job.count", count), attribute.Bool("job.import_skipped", true))
		return nil
	}

	payload, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			span.SetAttributes(attribute.Bool("job.import_skipped", true))
			return nil
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("read job import file: %w", err)
	}
	if len(payload) == 0 {
		return nil
	}

	var jobs []Job
	if err := json.Unmarshal(payload, &jobs); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("decode job import file: %w", err)
	}
	if len(jobs) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("begin import tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for i := range jobs {
		normalizeJobSlices(&jobs[i])
		if jobs[i].CreatedAt.IsZero() {
			jobs[i].CreatedAt = time.Now().UTC()
		}
		if jobs[i].UpdatedAt.IsZero() {
			jobs[i].UpdatedAt = jobs[i].CreatedAt
		}
		if err := s.insertJob(ctx, tx, jobs[i]); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("commit import: %w", err)
	}

	migratedPath := path + jsonImportSuffix
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		logger.Log.WarnContext(ctx, "jobs_import_archive_dir_failed",
			"module", "jobs",
			"imported_count", len(jobs),
			"source", path,
			"error", err,
		)
	} else if err := os.Rename(path, migratedPath); err != nil {
		// Rows are already committed; do not fail boot — next start skips import (count > 0).
		logger.Log.WarnContext(ctx, "jobs_import_archive_failed",
			"module", "jobs",
			"imported_count", len(jobs),
			"source", path,
			"archived", migratedPath,
			"error", err,
		)
		migratedPath = path
	}

	span.SetAttributes(attribute.Int("job.count", len(jobs)))
	logger.Log.InfoContext(ctx, "jobs_imported",
		"module", "jobs",
		"imported_count", len(jobs),
		"source", path,
		"archived", migratedPath,
	)
	return nil
}

func (s *PostgresStore) reclaimStaleJobs(ctx context.Context) error {
	ctx, span := otel.Tracer(observability.TracerDB).Start(ctx, "db.reclaim_stale_jobs")
	defer span.End()

	selfRes, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = $1,
    message = $2,
    execution_ended_at = COALESCE(execution_ended_at, NOW()),
    updated_at = NOW()
WHERE status IN ($3, $4)
  AND targets @> $5::jsonb`,
		string(StatusSucceeded),
		"assumed succeeded after self-restart",
		string(StatusPlanned),
		string(StatusRunning),
		fmt.Sprintf(`["%s"]`, SelfDeployTarget),
	)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("reclaim self-deploy jobs: %w", err)
	}
	selfCount, _ := selfRes.RowsAffected()

	failRes, err := s.db.ExecContext(ctx, `
UPDATE jobs
SET status = $1,
    message = $2,
    execution_ended_at = COALESCE(execution_ended_at, NOW()),
    updated_at = NOW()
WHERE status IN ($3, $4)`,
		string(StatusFailed),
		"interrupted by process restart",
		string(StatusPlanned),
		string(StatusRunning),
	)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return fmt.Errorf("reclaim interrupted jobs: %w", err)
	}
	failCount, _ := failRes.RowsAffected()

	span.SetAttributes(
		attribute.Int64("job.reclaimed_succeeded", selfCount),
		attribute.Int64("job.reclaimed_failed", failCount),
	)

	if selfCount > 0 {
		logger.Log.InfoContext(ctx, "jobs_reclaimed_succeeded",
			"module", "jobs",
			"reclaimed_succeeded", selfCount,
			"target", SelfDeployTarget,
		)
	}
	if failCount > 0 {
		logger.Log.InfoContext(ctx, "jobs_reclaimed_failed",
			"module", "jobs",
			"reclaimed_failed", failCount,
		)
	}
	return nil
}
