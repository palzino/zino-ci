CREATE TABLE jobs (
  id TEXT PRIMARY KEY,
  trigger TEXT NOT NULL,
  repo TEXT NOT NULL,
  ref TEXT NOT NULL,
  before_sha TEXT,
  after_sha TEXT,
  status TEXT NOT NULL,
  message TEXT,
  traceparent TEXT,
  changed_paths JSONB NOT NULL DEFAULT '[]',
  targets JSONB NOT NULL DEFAULT '[]',
  checkouts JSONB NOT NULL DEFAULT '[]',
  rollout_groups JSONB NOT NULL DEFAULT '[]',
  steps JSONB NOT NULL DEFAULT '[]',
  execution_started_at TIMESTAMPTZ,
  execution_ended_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX jobs_created_at_idx ON jobs (created_at DESC);
CREATE INDEX jobs_status_idx ON jobs (status);
