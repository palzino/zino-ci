CREATE TABLE poll_state (
  scope TEXT NOT NULL,
  ref TEXT NOT NULL,
  sha TEXT NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (scope, ref)
);
