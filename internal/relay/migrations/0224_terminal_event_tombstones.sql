-- Compact permanent replay identity; no terminal frame is retained here.
CREATE TABLE IF NOT EXISTS terminal_event_tombstones (
  machine_id VARCHAR(191) NOT NULL,
  delivery_id VARCHAR(191) NOT NULL,
  session_id VARCHAR(191) NOT NULL,
  session_seq BIGINT NOT NULL,
  type VARCHAR(64) NOT NULL,
  payload_sha CHAR(64) NOT NULL,
  status VARCHAR(16) NOT NULL,
  last_error TEXT NULL,
  moved_at DATETIME(6) NOT NULL,
  PRIMARY KEY (machine_id, delivery_id),
  UNIQUE KEY uniq_terminal_tombstone_session_seq (machine_id, session_id, session_seq),
  KEY idx_terminal_tombstone_moved (moved_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
