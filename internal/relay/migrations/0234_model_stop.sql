-- CAP-RL: additive, repeatable. No existing session/delivery data is rewritten.
CREATE TABLE IF NOT EXISTS session_model_stops (
  owner VARCHAR(191) NOT NULL,
  session_id VARCHAR(160) NOT NULL,
  state VARCHAR(24) NOT NULL,
  body JSON NOT NULL,
  PRIMARY KEY (owner, session_id),
  KEY idx_model_stop_state (state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS model_stop_breakers (
  owner VARCHAR(191) NOT NULL,
  machine_id VARCHAR(160) NOT NULL,
  vendor VARCHAR(32) NOT NULL,
  body JSON NOT NULL,
  PRIMARY KEY (owner, machine_id, vendor)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS model_stop_observations (
  owner VARCHAR(191) NOT NULL,
  session_id VARCHAR(160) NOT NULL,
  event_key CHAR(64) NOT NULL,
  body JSON NOT NULL,
  PRIMARY KEY (owner, session_id, event_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
