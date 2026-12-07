-- Keep running for one release so an older relay can read the same rows.
ALTER TABLE sessions ADD COLUMN phase VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN phase_run_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN phase_legacy BOOLEAN NOT NULL DEFAULT 1;
ALTER TABLE sessions ADD COLUMN phase_generation VARCHAR(191) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN phase_failure_json JSON NULL;
ALTER TABLE sessions ADD COLUMN phase_wait_started_at DATETIME(6) NULL;
ALTER TABLE sessions ADD COLUMN phase_wait_notified_at DATETIME(6) NULL;
UPDATE sessions SET phase = CASE WHEN running = 1 AND ended_at IS NULL THEN 'ready' ELSE 'ended' END, phase_run_id = UUID() WHERE phase = '';
