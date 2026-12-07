CREATE TABLE IF NOT EXISTS session_waits (
  session_id VARCHAR(191) NOT NULL,
  wait_id VARCHAR(191) NOT NULL,
  kind VARCHAR(32) NOT NULL,
  carrier VARCHAR(64) NOT NULL,
  epoch VARCHAR(191) NOT NULL,
  rev BIGINT NOT NULL,
  projection_rev BIGINT NOT NULL DEFAULT 0,
  payload_kind VARCHAR(32) NOT NULL,
  payload JSON NOT NULL,
  state VARCHAR(32) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  answered_at DATETIME(6) NULL,
  PRIMARY KEY (session_id, wait_id),
  KEY idx_session_waits_state (session_id, state),
  KEY idx_session_waits_approval_history (state, kind, carrier, answered_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS session_wait_positions (
  session_id VARCHAR(191) NOT NULL PRIMARY KEY,
  epoch VARCHAR(191) NOT NULL,
  projection_rev BIGINT NOT NULL,
  rev BIGINT NOT NULL,
  carry_open TINYINT(1) NOT NULL DEFAULT 0,
  retired_epochs JSON NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
