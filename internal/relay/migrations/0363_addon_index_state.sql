CREATE TABLE IF NOT EXISTS addon_index_state (
  id TINYINT NOT NULL,
  generated_at_ms BIGINT NOT NULL,
  index_sha256 CHAR(64) NOT NULL,
  accepted_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
