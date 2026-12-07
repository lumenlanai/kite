-- Additive producer ledger. Rollback the binary, retain these tables and all queued events.
CREATE TABLE IF NOT EXISTS storage_streams (
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL, seq BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(owner,registry_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_inventory (
 object_hash CHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 registry_id VARCHAR(64) NOT NULL, bucket VARCHAR(64) NOT NULL, object_key VARCHAR(1024) NOT NULL,
 version_id VARCHAR(256) NOT NULL DEFAULT '', revision BIGINT NOT NULL, present BOOLEAN NOT NULL,
 size_bytes BIGINT NOT NULL, etag VARCHAR(256) NOT NULL, resource_ref VARCHAR(256) NOT NULL,
 observed_at DATETIME(6) NOT NULL, seq BIGINT NOT NULL,
 KEY storage_inventory_stream(owner,registry_id,object_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_outbox (
 event_id CHAR(32) NOT NULL PRIMARY KEY, object_hash CHAR(64) NOT NULL, revision BIGINT NOT NULL,
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL, seq BIGINT NOT NULL,
 payload JSON NOT NULL, state VARCHAR(16) NOT NULL DEFAULT 'pending', attempts INT NOT NULL DEFAULT 0,
 next_at DATETIME(6) NOT NULL, receipt JSON NULL,
 UNIQUE KEY storage_outbox_revision(object_hash,revision), KEY storage_outbox_due(state,next_at),
 KEY storage_outbox_stream(owner,registry_id,seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- History retains independently frozen revisions for stable cutoff pagination and outbox repair.
CREATE TABLE IF NOT EXISTS storage_inventory_history (
 object_hash CHAR(64) NOT NULL, revision BIGINT NOT NULL, owner VARCHAR(191) NOT NULL,
 registry_id VARCHAR(64) NOT NULL, seq BIGINT NOT NULL, observed_at DATETIME(6) NOT NULL,
 payload JSON NOT NULL, PRIMARY KEY(object_hash,revision),
 KEY storage_history_cutoff(registry_id,observed_at,object_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- Signed PUT intent is durable before handing out a URL; HEAD resolves lost completion replies.
CREATE TABLE IF NOT EXISTS storage_probes (
 object_hash CHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL, object_key VARCHAR(1024) NOT NULL,
 writable_until DATETIME(6) NOT NULL, next_at DATETIME(6) NOT NULL,
 KEY storage_probe_due(next_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_snapshot_log (
 snapshot_id VARCHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 registry_id VARCHAR(64) NOT NULL, payload JSON NOT NULL, state VARCHAR(16) NOT NULL,
 created_at DATETIME(6) NOT NULL, receipt JSON NULL, KEY storage_snapshot_last(owner,registry_id,created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_maintenance_runs (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, kind VARCHAR(32) NOT NULL,
 started_at DATETIME(6) NOT NULL, finished_at DATETIME(6) NULL,
 repaired BIGINT NOT NULL DEFAULT 0, error_code VARCHAR(64) NOT NULL DEFAULT ''
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_assertion_jti (
 jti_hash CHAR(64) NOT NULL PRIMARY KEY, expires_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_import_progress (
 owner VARCHAR(191) NOT NULL, source VARCHAR(32) NOT NULL, cursor_value VARCHAR(1024) NOT NULL,
 updated_at DATETIME(6) NOT NULL, PRIMARY KEY(owner,source)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- Read-only, immutable actual-database exports, independent of producer inventory.
CREATE TABLE IF NOT EXISTS storage_inventory_exports (
 export_id CHAR(64) NOT NULL, object_hash CHAR(64) NOT NULL, owner VARCHAR(191) NOT NULL,
 payload JSON NOT NULL, PRIMARY KEY(export_id,object_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_inventory_export_runs (
 export_id CHAR(64) NOT NULL PRIMARY KEY, registry_id VARCHAR(64) NOT NULL,
 cutoff DATETIME(6) NOT NULL, created_at DATETIME(6) NOT NULL, item_count BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Remember which pre-activation accounts require an approved historical import.
-- This marker prevents empty/new-write baselines from hiding old bytes.
INSERT IGNORE INTO storage_import_progress(owner,source,cursor_value,updated_at)
 SELECT owner,'required','',UTC_TIMESTAMP(6) FROM (
 SELECT owner FROM machine_tokens UNION SELECT owner FROM agent_task_docs
 UNION SELECT owner FROM action_images UNION SELECT account_id AS owner FROM session_archives
 UNION SELECT owner FROM artifact_refs
 ) existing_owners WHERE owner<>'';
