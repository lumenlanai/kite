-- Additive only. Backfill is an explicit offline job, never part of startup DDL.
ALTER TABLE agent_tasks ADD COLUMN origin VARCHAR(16) NOT NULL DEFAULT '';
CREATE INDEX idx_sessions_task ON sessions (task_id);
CREATE TABLE IF NOT EXISTS light_action_migration (
 id TINYINT NOT NULL PRIMARY KEY,
 last_owner VARCHAR(191) NOT NULL DEFAULT '',
 last_session_id VARCHAR(191) NOT NULL DEFAULT '',
 completed TINYINT(1) NOT NULL DEFAULT 0,
 baseline_json MEDIUMTEXT NULL,
 readback_json MEDIUMTEXT NULL,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
INSERT IGNORE INTO light_action_migration (id,updated_at) VALUES (1,UTC_TIMESTAMP(6));
CREATE TABLE IF NOT EXISTS light_action_migration_rows (
 session_id VARCHAR(191) NOT NULL PRIMARY KEY,
 owner VARCHAR(191) NOT NULL,
 task_id VARCHAR(64) NOT NULL,
 applied TINYINT NOT NULL DEFAULT 0,
 previous_role VARCHAR(16) NOT NULL DEFAULT '',
 migrated_at DATETIME(6) NOT NULL,
 KEY idx_light_migration_owner (applied,owner,session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS light_action_migration_log (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
 kind VARCHAR(32) NOT NULL,
 payload MEDIUMTEXT NOT NULL,
 created_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE light_action_migration_rows ADD COLUMN original_title VARCHAR(200) NOT NULL DEFAULT '';
