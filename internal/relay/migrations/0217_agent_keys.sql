-- Runtime-key metadata only. No secret values, seeds, pickup material or ciphertext.
-- Additive and reentrant: an older relay ignores these tables on rollback.
CREATE TABLE IF NOT EXISTS agent_key_owners (
 owner VARCHAR(128) NOT NULL PRIMARY KEY,
 owner_key_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 current_binding VARCHAR(128) NOT NULL DEFAULT '',
 facts JSON NOT NULL
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS agent_keys (
 owner VARCHAR(128) NOT NULL,
 binding_id VARCHAR(128) NOT NULL,
 auth_seq BIGINT UNSIGNED NOT NULL,
 state VARCHAR(32) NOT NULL,
 vault_version BIGINT UNSIGNED NOT NULL,
 consistent BOOLEAN NOT NULL,
 owner_key_seq BIGINT UNSIGNED NOT NULL,
 retired_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(owner,binding_id)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS agent_key_deliveries (
 owner VARCHAR(128) NOT NULL,
 release_id VARCHAR(128) NOT NULL,
 metadata JSON NOT NULL,
 PRIMARY KEY(owner,release_id)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS agent_key_stop_operations (
 owner VARCHAR(128) NOT NULL,
 operation_id VARCHAR(128) NOT NULL,
 metadata JSON NOT NULL,
 PRIMARY KEY(owner,operation_id)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS agent_key_revoke_outbox (
 owner VARCHAR(128) NOT NULL,
 operation_id VARCHAR(128) NOT NULL,
 metadata JSON NOT NULL,
 PRIMARY KEY(owner,operation_id)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS agent_key_machine_epochs (
 machine_id VARCHAR(128) NOT NULL PRIMARY KEY,
 owner VARCHAR(128) NOT NULL,
 epoch BIGINT UNSIGNED NOT NULL,
 boot_id VARCHAR(128) NOT NULL DEFAULT '',
 notified BOOLEAN NOT NULL DEFAULT FALSE
) ENGINE=InnoDB;
