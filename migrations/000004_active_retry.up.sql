-- Serialize duplicate clicks across processes while retaining every attempt.
CREATE UNIQUE INDEX jobs_active_retry_idx ON jobs (trigger)
WHERE trigger LIKE 'retry:%' AND status IN ('planned', 'running');
