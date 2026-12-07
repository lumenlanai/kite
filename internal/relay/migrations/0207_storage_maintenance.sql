-- Additive and restartable: each ADD COLUMN / CREATE INDEX is inspected before replay.
-- history was created by 0206 in this unreleased version; its auto-increment rebuild
-- is scheduled before writers start, while the new table is empty.
ALTER TABLE storage_inventory_history ADD COLUMN id BIGINT NOT NULL AUTO_INCREMENT UNIQUE;
ALTER TABLE storage_inventory_history ADD COLUMN repair_checked BOOLEAN NOT NULL DEFAULT FALSE;
CREATE INDEX storage_history_incremental ON storage_inventory_history(repair_checked,id);
CREATE INDEX storage_history_owner ON storage_inventory_history(owner,registry_id,object_hash,revision);
ALTER TABLE storage_outbox ADD COLUMN last_error TEXT NULL;
CREATE INDEX storage_outbox_pending ON storage_outbox(owner,registry_id,state,seq);
CREATE INDEX storage_outbox_dead ON storage_outbox(state,owner,registry_id);
ALTER TABLE storage_snapshot_log ADD COLUMN last_error TEXT NULL;
ALTER TABLE storage_snapshot_log ADD COLUMN attempts INT NOT NULL DEFAULT 0;
ALTER TABLE storage_snapshot_log ADD COLUMN next_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6);
CREATE INDEX storage_snapshot_health ON storage_snapshot_log(state,owner,registry_id);
ALTER TABLE storage_probes ADD COLUMN attempts INT NOT NULL DEFAULT 0;
ALTER TABLE storage_probes ADD COLUMN checks INT NOT NULL DEFAULT 0;
ALTER TABLE storage_probes ADD COLUMN delete_attempts INT NOT NULL DEFAULT 0;
CREATE INDEX storage_probe_owner ON storage_probes(owner);
CREATE TABLE IF NOT EXISTS storage_maintenance_cursors (
 name VARCHAR(64) NOT NULL PRIMARY KEY, cursor_id BIGINT NOT NULL DEFAULT 0,
 cursor_text VARCHAR(191) NOT NULL DEFAULT '', scanned BIGINT NOT NULL DEFAULT 0
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_probe_failures (
 object_hash CHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 object_key VARCHAR(1024) NOT NULL, last_error TEXT NOT NULL, failed_at DATETIME(6) NOT NULL,
 KEY storage_probe_failure_owner(owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX storage_jti_expiry ON storage_assertion_jti(expires_at);
ALTER TABLE storage_inventory_export_runs ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'complete';
ALTER TABLE storage_inventory_export_runs ADD COLUMN source_cursor VARCHAR(1200) NOT NULL DEFAULT '';
ALTER TABLE storage_inventory_export_runs ADD COLUMN source_epoch BIGINT NOT NULL DEFAULT 0;
CREATE INDEX storage_export_expiry ON storage_inventory_export_runs(created_at,export_id);
CREATE INDEX storage_export_registry ON storage_inventory_export_runs(registry_id,state);
-- Retain the unused legacy table on binary rollback; ordinary writes never touch it.
CREATE TABLE IF NOT EXISTS storage_actual_epochs (
 registry_id VARCHAR(64) NOT NULL PRIMARY KEY, epoch BIGINT NOT NULL DEFAULT 0
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
INSERT IGNORE INTO storage_actual_epochs(registry_id) VALUES('kite-dossier-v1'),('kite-action-images-v1');
ALTER TABLE action_projects ADD COLUMN storage_deleting BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT;
CREATE TABLE IF NOT EXISTS storage_purge_jobs (
 owner VARCHAR(191) NOT NULL, project_id VARCHAR(64) NOT NULL,
 phase VARCHAR(16) NOT NULL DEFAULT 'images', cursor_value VARCHAR(1024) NOT NULL DEFAULT '',
 next_at DATETIME(6) NOT NULL, last_error TEXT NULL,
 PRIMARY KEY(owner,project_id), KEY storage_purge_due(next_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_purge_objects (
 object_hash CHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 project_id VARCHAR(64) NOT NULL, object_key VARCHAR(1024) NOT NULL,
 state VARCHAR(16) NOT NULL DEFAULT 'pending', next_at DATETIME(6) NOT NULL, last_error TEXT NULL,
 KEY storage_purge_object_due(state,next_at), KEY storage_purge_project(owner,project_id,state), KEY storage_purge_key(owner,object_key(191))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
ALTER TABLE storage_purge_objects ADD COLUMN attempts INT NOT NULL DEFAULT 0;
CREATE INDEX storage_export_owner ON storage_inventory_exports(export_id,owner,object_hash);
CREATE INDEX storage_export_cleanup_owner ON storage_inventory_exports(owner);
CREATE TABLE IF NOT EXISTS storage_snapshot_builds (
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL, registry_revision BIGINT NOT NULL,
 cutoff DATETIME(6) NOT NULL, after_hash CHAR(64) NOT NULL DEFAULT '',
 digest_state BLOB NULL, item_count BIGINT NOT NULL DEFAULT 0, size_bytes BIGINT NOT NULL DEFAULT 0,
 snapshot_id VARCHAR(64) NOT NULL DEFAULT '', last_error TEXT NULL,
 PRIMARY KEY(owner,registry_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_operator_audit (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, kind VARCHAR(32) NOT NULL, object_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL, actor VARCHAR(191) NOT NULL, reason VARCHAR(512) NOT NULL,
 result VARCHAR(32) NOT NULL, detail TEXT NULL, created_at DATETIME(6) NOT NULL,
 KEY storage_ops_target(kind,object_id,result), KEY storage_ops_owner(owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_archive_generations (
 owner VARCHAR(191) NOT NULL, machine_id VARCHAR(191) NOT NULL, session_id VARCHAR(191) NOT NULL,
 object_session VARCHAR(256) NOT NULL, PRIMARY KEY(owner,machine_id,session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_snapshot_faults (
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL,
 last_error TEXT NOT NULL, failed_at DATETIME(6) NOT NULL, PRIMARY KEY(owner,registry_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Deletion invalidations contain hashes only and survive account cleanup until
-- every affected cut is invalidated. There is no shared business-writer row.
CREATE TABLE IF NOT EXISTS storage_actual_deletions (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, owner_hash CHAR(64) NOT NULL,
 registry_id VARCHAR(64) NOT NULL, source_created_at DATETIME(6) NOT NULL,
 created_at DATETIME(6) NOT NULL, checked BOOLEAN NOT NULL DEFAULT FALSE,
 next_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6), attempts INT NOT NULL DEFAULT 0, last_error TEXT NULL,
 KEY storage_actual_deletion_due(registry_id,checked,next_at,id),
 KEY storage_actual_deletion_expiry(checked,created_at,id),
 KEY storage_actual_deletion_cut(registry_id,checked,source_created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
ALTER TABLE storage_actual_epochs ADD COLUMN last_deleted_at DATETIME(6) NOT NULL DEFAULT '1000-01-01 00:00:00';

CREATE INDEX storage_snapshot_owner_time ON storage_snapshot_log(owner,state,created_at,registry_id);
