-- One installation of a stateless file handler can run on several computers.
ALTER TABLE addon_installs ADD COLUMN run_all_machines TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE addon_installs ADD COLUMN pending_candidate_json JSON NULL;

CREATE TABLE IF NOT EXISTS addon_install_targets (
  install_id             VARCHAR(64) NOT NULL,
  machine_id             VARCHAR(64) NOT NULL,
  state                  ENUM('waiting','installing','active','disabled','revoked','broken','failed') NOT NULL DEFAULT 'waiting',
  code                   VARCHAR(64) NULL,
  version                VARCHAR(64) NOT NULL,
  manifest_sha256        CHAR(64) NOT NULL,
  prepare_id             CHAR(26) NULL,
  prepare_started_at_ms  BIGINT NULL,
  pending_version        VARCHAR(64) NULL,
  package_sha256         CHAR(64) NULL,
  updated_at_ms          BIGINT NOT NULL,
  PRIMARY KEY (install_id, machine_id),
  KEY ix_addon_target_machine (machine_id, state),
  KEY ix_addon_target_prepare (state, prepare_started_at_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
