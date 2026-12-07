-- Content-free session activity projection for internal operations reporting.
-- Workspace, title, prompts, terminal output and archives are intentionally absent.

CREATE TABLE IF NOT EXISTS session_runs (
  run_id VARCHAR(191) NOT NULL,
  account_id VARCHAR(191) NOT NULL,
  machine_id VARCHAR(191) NOT NULL,
  session_id VARCHAR(191) NOT NULL,
  agent VARCHAR(64) NOT NULL DEFAULT '',
  vendor VARCHAR(64) NOT NULL DEFAULT '',
  session_type VARCHAR(32) NOT NULL DEFAULT 'agent',
  started_at DATETIME(6) NOT NULL,
  ended_at DATETIME(6) NULL,
  end_reason VARCHAR(64) NOT NULL DEFAULT '',
  active_session_id VARCHAR(191) NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (run_id),
  UNIQUE KEY uq_session_runs_active (active_session_id),
  KEY idx_session_runs_account_time (account_id, started_at),
  KEY idx_session_runs_machine_time (machine_id, started_at),
  KEY idx_session_runs_session_time (session_id, started_at),
  KEY idx_session_runs_time (started_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
