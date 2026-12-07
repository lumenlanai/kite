CREATE TABLE dsh_containers (
  id VARCHAR(64) NOT NULL PRIMARY KEY,
  owner VARCHAR(255) NOT NULL,
  name VARCHAR(255) NOT NULL,
  agent VARCHAR(64) NOT NULL,
  channel VARCHAR(16) NOT NULL,
  purpose ENUM('interactive','run') NOT NULL,
  spec VARCHAR(32) NOT NULL,
  state VARCHAR(32) NOT NULL,
  last_code VARCHAR(64) NOT NULL DEFAULT '',
  machine_id VARCHAR(255) NULL,
  provider VARCHAR(32) NOT NULL,
  provider_ref VARCHAR(1024) NOT NULL DEFAULT '',
  idle_deadline_ms BIGINT NOT NULL DEFAULT 0,
  archive_deadline_ms BIGINT NOT NULL DEFAULT 0,
  saved_seq BIGINT NOT NULL DEFAULT 0,
  saved_bytes BIGINT NOT NULL DEFAULT 0,
  saved_sha256 CHAR(64) NOT NULL DEFAULT '',
  create_idem_key VARCHAR(128) NULL,
  saved_at_ms BIGINT NOT NULL DEFAULT 0,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  active_interactive_owner VARCHAR(255) GENERATED ALWAYS AS (
    CASE WHEN purpose = 'interactive' AND state IN ('starting','running','idle','saving') THEN owner ELSE NULL END
  ) STORED,
  UNIQUE KEY uq_dsh_containers_active_owner (active_interactive_owner),
  UNIQUE KEY uq_dsh_containers_create (owner, create_idem_key),
  KEY idx_dsh_containers_owner_state (owner, state)
);

CREATE TABLE dsh_hosted_runs (
  id VARCHAR(64) NOT NULL PRIMARY KEY,
  owner VARCHAR(255) NOT NULL,
  client VARCHAR(64) NOT NULL,
  idem_key VARCHAR(512) NOT NULL,
  container_id VARCHAR(64) NOT NULL,
  workflow_id VARCHAR(255) NOT NULL,
  workflow_version VARCHAR(64) NOT NULL,
  state VARCHAR(32) NOT NULL,
  last_code VARCHAR(64) NOT NULL DEFAULT '',
  timeout_sec INT NOT NULL,
  request_json MEDIUMTEXT NOT NULL,
  request_sha256 CHAR(64) NOT NULL,
  max_model_points BIGINT NULL,
  created_at_ms BIGINT NOT NULL,
  started_at_ms BIGINT NOT NULL DEFAULT 0,
  ended_at_ms BIGINT NOT NULL DEFAULT 0,
  UNIQUE KEY uq_dsh_hosted_runs_idem (idem_key),
  KEY idx_dsh_hosted_runs_owner_state (owner, state)
);

CREATE TABLE dsh_run_outputs (
  id VARCHAR(64) NOT NULL PRIMARY KEY,
  run_id VARCHAR(64) NOT NULL,
  owner VARCHAR(255) NOT NULL,
  path VARCHAR(512) NOT NULL,
  bytes BIGINT NOT NULL,
  storage_object VARCHAR(1024) NOT NULL,
  state ENUM('kept','held','deleted') NOT NULL,
  hold_until_ms BIGINT NULL,
  reminded_at_ms BIGINT NULL,
  idem_key VARCHAR(768) NOT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  UNIQUE KEY uq_dsh_run_outputs_idem (idem_key),
  KEY idx_dsh_run_outputs_state_hold (state, hold_until_ms)
);
