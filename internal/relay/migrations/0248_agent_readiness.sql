CREATE TABLE IF NOT EXISTS agent_readiness (
  machine_id VARCHAR(191) NOT NULL,
  agent VARCHAR(64) NOT NULL,
  checked_at BIGINT NOT NULL,
  invalidated BOOLEAN NOT NULL DEFAULT FALSE,
  result_json JSON NOT NULL,
  PRIMARY KEY (machine_id, agent)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
