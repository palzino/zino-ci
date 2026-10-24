-- Additive job outcome storage for the dashboard overhaul.
--
-- reject_kind classifies rejected jobs: 'branch-gating' for expected ref
-- gating, 'other' for genuine misconfiguration, '' for rows written before
-- classification existed. The backfill matches the planner's stable refusal
-- phrase "is not allowed for repo" (see internal/planner/planner.go
-- rejectionError docs); the phrase is asserted by a jobs-package test
-- (TestRejectGatingPhraseSyncedAcrossBackfill) so the two cannot drift
-- silently. Anything not backfilled stays '' and is presented
-- conservatively as unexpected, i.e. never hidden by default.
ALTER TABLE jobs ADD COLUMN reject_kind TEXT NOT NULL DEFAULT '';

-- target_results records the per-target deployment outcome for jobs executed
-- after this migration. Legacy jobs keep the empty default; presentations must
-- treat missing results as unknown instead of inferring them.
ALTER TABLE jobs ADD COLUMN target_results JSONB NOT NULL DEFAULT '[]';

CREATE INDEX jobs_repo_idx ON jobs (repo);

UPDATE jobs
SET reject_kind = 'branch-gating'
WHERE status = 'rejected'
  AND message LIKE '%is not allowed for repo%';
