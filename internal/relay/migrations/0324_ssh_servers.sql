CREATE TABLE IF NOT EXISTS ssh_servers (
    id VARCHAR(64) PRIMARY KEY,
    scope_kind ENUM('personal','team','org') NOT NULL,
    scope_id VARCHAR(191) NOT NULL,
    name VARCHAR(191) NOT NULL,
    host VARCHAR(253) NOT NULL,
    port SMALLINT UNSIGNED NOT NULL,
    username VARCHAR(191) NOT NULL,
    auth_method ENUM('password','key') NOT NULL,
    credential_id VARCHAR(64) NULL,
    host_key_state ENUM('unverified','trusted') NOT NULL,
    host_key_alg VARCHAR(64) NULL,
    host_key_fp VARCHAR(128) NULL,
    host_key_pending_alg VARCHAR(64) NULL,
    host_key_pending_fp VARCHAR(128) NULL,
    state ENUM('active','disabled','deleted') NOT NULL,
    created_by VARCHAR(191) NOT NULL,
    create_idem_key VARCHAR(160) CHARACTER SET ascii COLLATE ascii_bin NULL,
    created_at_ms BIGINT NOT NULL,
    updated_at_ms BIGINT NOT NULL,
    version BIGINT UNSIGNED NOT NULL,
    UNIQUE KEY ssh_servers_create_idem (created_by, create_idem_key),
    KEY ssh_servers_scope_state (scope_kind, scope_id, state)
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS ssh_credentials (
    id VARCHAR(64) PRIMARY KEY,
    server_id VARCHAR(64) NOT NULL,
    rev BIGINT UNSIGNED NOT NULL,
    method ENUM('password','key') NOT NULL,
    sealed MEDIUMBLOB NULL,
    created_by VARCHAR(191) NOT NULL,
    created_at_ms BIGINT NOT NULL,
    retired_at_ms BIGINT NOT NULL DEFAULT 0,
    UNIQUE KEY ssh_credentials_server_rev (server_id, rev)
) ENGINE=InnoDB;

ALTER TABLE sessions ADD COLUMN server_id VARCHAR(191) NULL;
ALTER TABLE sessions ADD COLUMN target_json JSON NULL;
ALTER TABLE sessions ADD COLUMN operator_session_id VARCHAR(191) NULL;
CREATE INDEX idx_sessions_server ON sessions (server_id);
