CREATE TABLE IF NOT EXISTS addon_revocations (
  name VARCHAR(40) NOT NULL,
  version VARCHAR(64) NOT NULL,
  reason_json TEXT NOT NULL,
  seen_at_ms BIGINT NOT NULL,
  PRIMARY KEY (name, version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
