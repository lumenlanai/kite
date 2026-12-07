CREATE TABLE IF NOT EXISTS mcp_call_counters (
  member VARCHAR(255) NOT NULL,
  service_id VARCHAR(64) NOT NULL DEFAULT '',
  window_kind ENUM('minute','day') NOT NULL,
  window_start_ms BIGINT NOT NULL,
  calls INT NOT NULL,
  PRIMARY KEY (member, window_kind, service_id, window_start_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
