package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"zino-ci/internal/buildinfo"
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
       changed_paths, targets, checkouts, rollout_groups, steps, target_results,
       reject_kind, execution_started_at, execution_ended_at, created_at, updated_at
FROM jobs
ORDER BY created_at DESC, id DESC`)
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

// summarySelect selects every job column except the potentially large steps
// and changed_paths payloads so dashboard pages never load full logs.
const summarySelect = `
SELECT id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
       '[]'::jsonb AS changed_paths, targets, checkouts, rollout_groups, '[]'::jsonb AS steps,
       target_results, reject_kind, execution_started_at, execution_ended_at, created_at, updated_at
FROM jobs`

// summaryFilterClauses builds the WHERE fragment for a SummaryQuery and its
// positional arguments, starting numbering at 1. The gating clause is purely
// mechanical: callers decide whether expected branch-gating rejections are
// visible.
func summaryFilterClauses(query SummaryQuery) (string, []any) {
	var clauses []string
	var args []any

	if query.Repo != "" {
		args = append(args, query.Repo)
		clauses = append(clauses, fmt.Sprintf("repo = $%d", len(args)))
	}
	if query.Ref != "" {
		// Escape LIKE metacharacters so the filter matches the literal text.
		pattern := strings.ReplaceAll(query.Ref, `\`, `\\`)
		pattern = strings.ReplaceAll(pattern, `%`, `\%`)
		pattern = strings.ReplaceAll(pattern, `_`, `\_`)
		args = append(args, "%"+pattern+"%")
		clauses = append(clauses, fmt.Sprintf("ref ILIKE $%d ESCAPE '\\'", len(args)))
	}
	if len(query.Statuses) > 0 {
		placeholders := make([]string, 0, len(query.Statuses))
		for _, status := range query.Statuses {
			args = append(args, string(status))
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		clauses = append(clauses, "status IN ("+strings.Join(placeholders, ", ")+")")
	}
	if !query.IncludeGating {
		clauses = append(clauses, "(status <> '"+string(StatusRejected)+"' OR reject_kind <> '"+RejectKindBranchGating+"')")
	}

	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *PostgresStore) ListSummaries(ctx context.Context, query SummaryQuery) ([]Job, error) {
	where, args := summaryFilterClauses(query)

	limit := query.Limit
	if limit <= 0 {
		limit = 25
	}
	offset := max(query.Offset, 0)
	args = append(args, limit, offset)

	rows, err := s.db.QueryContext(ctx, summarySelect+where+fmt.Sprintf(`
ORDER BY created_at DESC, id DESC
LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("list job summaries: %w", err)
	}
	defer rows.Close()

	out := []Job{}
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job summaries: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) SummaryCounts(ctx context.Context, query SummaryQuery) (SummaryCounts, error) {
	counts := SummaryCounts{ByStatus: map[string]int{}}

	// The counting scope includes expected gating so HiddenGating can report
	// it and the totals stay honest; visibility only filters the page rows.
	scope, scopeArgs := summaryFilterClauses(SummaryQuery{Repo: query.Repo, Ref: query.Ref, IncludeGating: true})
	rows, err := s.db.QueryContext(ctx, `
SELECT status, reject_kind, COUNT(*)
FROM jobs`+scope+`
GROUP BY status, reject_kind`, scopeArgs...)
	if err != nil {
		return counts, fmt.Errorf("count jobs by status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status, kind string
		var count int
		if err := rows.Scan(&status, &kind, &count); err != nil {
			return counts, fmt.Errorf("scan job status counts: %w", err)
		}
		counts.ByStatus[status] += count
		counts.All += count
		if status == string(StatusRejected) && kind == RejectKindBranchGating {
			counts.HiddenGating += count
		}
	}
	if err := rows.Err(); err != nil {
		return counts, fmt.Errorf("iterate job status counts: %w", err)
	}

	// Repository choices stay global so operators can switch directly between
	// repos even when the current filters match no jobs.
	repoRows, err := s.db.QueryContext(ctx, `SELECT DISTINCT repo FROM jobs ORDER BY repo`)
	if err != nil {
		return counts, fmt.Errorf("list job repos: %w", err)
	}
	defer repoRows.Close()
	for repoRows.Next() {
		var repo string
		if err := repoRows.Scan(&repo); err != nil {
			return counts, fmt.Errorf("scan job repo: %w", err)
		}
		counts.Repos = append(counts.Repos, repo)
	}
	if err := repoRows.Err(); err != nil {
		return counts, fmt.Errorf("iterate job repos: %w", err)
	}

	fullWhere, fullArgs := summaryFilterClauses(query)
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs`+fullWhere,
		fullArgs...,
	).Scan(&counts.Matching); err != nil {
		return counts, fmt.Errorf("count matching jobs: %w", err)
	}

	return counts, nil
}

func (s *PostgresStore) Get(ctx context.Context, id string) (Job, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
       changed_paths, targets, checkouts, rollout_groups, steps, target_results,
       reject_kind, execution_started_at, execution_ended_at, created_at, updated_at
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
       changed_paths, targets, checkouts, rollout_groups, steps, target_results,
       reject_kind, execution_started_at, execution_ended_at, created_at, updated_at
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
		before, after, message, traceparent, rejectKind  sql.NullString
		changedPaths, targets, checkouts, rollout, steps []byte
		targetResults                                    []byte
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
		&targetResults,
		&rejectKind,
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
	job.RejectKind = rejectKind.String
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
	if err := json.Unmarshal(targetResults, &job.TargetResults); err != nil {
		return Job{}, fmt.Errorf("decode target_results: %w", err)
	}
	normalizeJobSlices(&job)
	return job, nil
}

type execContext interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *PostgresStore) insertJob(ctx context.Context, exec execContext, job Job) error {
	changedPaths, targets, checkouts, rollout, steps, targetResults, err := marshalJobJSON(job)
	if err != nil {
		return err
	}

	_, err = exec.ExecContext(ctx, `
INSERT INTO jobs (
  id, trigger, repo, ref, before_sha, after_sha, status, message, traceparent,
  changed_paths, targets, checkouts, rollout_groups, steps, target_results,
  reject_kind, execution_started_at, execution_ended_at, created_at, updated_at
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9,
  $10::jsonb, $11::jsonb, $12::jsonb, $13::jsonb, $14::jsonb, $15::jsonb,
  $16, $17, $18, $19, $20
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
		targetResults,
		job.RejectKind,
		nullTime(job.ExecutionStartedAt),
		nullTime(job.ExecutionEndedAt),
		job.CreatedAt,
		job.UpdatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "jobs_active_retry_idx" {
			return ErrRetryInProgress
		}
		return fmt.Errorf("insert job: %w", err)
	}
	return nil
}

func (s *PostgresStore) updateJob(ctx context.Context, exec execContext, job Job) error {
	changedPaths, targets, checkouts, rollout, steps, targetResults, err := marshalJobJSON(job)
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
  target_results = $15::jsonb,
  reject_kind = $16,
  execution_started_at = $17,
  execution_ended_at = $18,
  updated_at = $19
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
		targetResults,
		job.RejectKind,
		nullTime(job.ExecutionStartedAt),
		nullTime(job.ExecutionEndedAt),
		job.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("update job: %w", err)
	}
	return nil
}

func marshalJobJSON(job Job) (changedPaths, targets, checkouts, rollout, steps, targetResults []byte, err error) {
	if changedPaths, err = json.Marshal(job.ChangedPaths); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode changed_paths: %w", err)
	}
	if targets, err = json.Marshal(job.Targets); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode targets: %w", err)
	}
	if checkouts, err = json.Marshal(job.Checkouts); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode checkouts: %w", err)
	}
	if rollout, err = json.Marshal(job.RolloutGroups); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode rollout_groups: %w", err)
	}
	if steps, err = json.Marshal(job.Steps); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode steps: %w", err)
	}
	if targetResults, err = json.Marshal(job.TargetResults); err != nil {
		return nil, nil, nil, nil, nil, nil, fmt.Errorf("encode target_results: %w", err)
	}
	return changedPaths, targets, checkouts, rollout, steps, targetResults, nil
}

func normalizeJobSlices(job *Job) {
	// Imports run after migrations, so legacy JSON jobs also need their
	// classification persisted for SQL filters and in-memory filters to agree.
	if job.Status == StatusRejected && job.RejectKind == RejectKindUnknown {
		job.RejectKind = job.RejectionKind()
	}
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
	if job.TargetResults == nil {
		job.TargetResults = []TargetResult{}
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

	verified, err := s.verifySelfRestartJobs(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	span.SetAttributes(attribute.Int("job.reclaimed_self_restart_verified", verified))

	// Legacy assumption for self-deploy jobs without a self-restart pending
	// marker (e.g. run by a binary older than ZDX-58).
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

// verifySelfRestartJobs settles interrupted jobs that recorded a self-restart
// pending marker: this process is the replacement, so it verifies its own
// identity against the marker and records the outcome (ZDX-58). Jobs without
// the marker are left for the legacy reclamation statements.
func (s *PostgresStore) verifySelfRestartJobs(ctx context.Context) (int, error) {
	filter, err := json.Marshal([]map[string]string{{"name": SelfRestartPendingStep}})
	if err != nil {
		return 0, err
	}
	selfRestartPendingFilter := string(filter)
	rows, err := s.db.QueryContext(ctx, `
SELECT id FROM jobs
WHERE status IN ($1, $2)
  AND steps @> $3::jsonb`,
		string(StatusPlanned),
		string(StatusRunning),
		selfRestartPendingFilter,
	)
	if err != nil {
		return 0, fmt.Errorf("find self-restart jobs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan self-restart job: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("find self-restart jobs: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("find self-restart jobs: %w", err)
	}

	build := buildinfo.Current()
	self := ProcessIdentity{InstanceID: build.InstanceID, Revision: build.Revision}
	verified := 0
	for _, id := range ids {
		job, err := s.Update(ctx, id, func(job *Job) error {
			if job.Status != StatusPlanned && job.Status != StatusRunning {
				return nil
			}
			VerifySelfRestart(job, self, time.Now().UTC())
			return nil
		})
		if err != nil {
			return verified, fmt.Errorf("verify self-restart job %s: %w", id, err)
		}
		verified++
		logger.Log.InfoContext(ctx, "jobs_self_restart_verified",
			"module", "jobs",
			"job_id", id,
			"status", string(job.Status),
			"message", job.Message,
		)
	}
	return verified, nil
}
