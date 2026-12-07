-- Durable update and per-session recovery records. Values are validated by relay.
CREATE TABLE IF NOT EXISTS machine_update_runs (
  run_id VARCHAR(64) NOT NULL PRIMARY KEY,
  machine_id VARCHAR(191) NOT NULL,
  account_id VARCHAR(191) NOT NULL,
  confirmation_hash CHAR(64) NULL,
  credential_id VARCHAR(191) NOT NULL DEFAULT '',
  receipt_json JSON NULL,
  target VARCHAR(191) NOT NULL,
  mode VARCHAR(16) NOT NULL,
  started_at DATETIME(6) NOT NULL,
  dispatched_at DATETIME(6) NULL,
  finished_at DATETIME(6) NULL,
  outcome VARCHAR(24) NOT NULL DEFAULT '',
  reason VARCHAR(64) NOT NULL DEFAULT '',
  sessions_json JSON NOT NULL,
  KEY machine_update_runs_machine_started (machine_id, started_at),
  KEY machine_update_runs_account (account_id, machine_id),
  KEY machine_update_runs_outcome_dispatched (outcome, dispatched_at),
  KEY machine_update_runs_outcome_started (outcome, started_at),
  UNIQUE KEY machine_update_runs_confirmation (confirmation_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
