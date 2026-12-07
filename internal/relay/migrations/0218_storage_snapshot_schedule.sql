-- Snapshot scheduling is independent per account and non-cache registry.
CREATE TABLE IF NOT EXISTS storage_snapshot_streams (
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL,
 last_certified_cutoff DATETIME(6) NULL, last_certified_revision BIGINT NULL,
 last_sent_at DATETIME(6) NULL, consecutive_failures INT NOT NULL DEFAULT 0,
 next_attempt_at DATETIME(6) NOT NULL DEFAULT '1000-01-01 00:00:00',
 budget_day DATE NULL, budget_used INT NOT NULL DEFAULT 0, budget_alert_day DATE NULL,
 attempt_seq BIGINT NOT NULL DEFAULT 0, risk_alerted_cutoff DATETIME(6) NULL, expired_alerted_cutoff DATETIME(6) NULL,
 last_error_code VARCHAR(64) NOT NULL DEFAULT '', updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY(owner, registry_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_snapshot_attempts (
 owner VARCHAR(191) NOT NULL, registry_id VARCHAR(64) NOT NULL,
 attempt_id BIGINT NOT NULL, snapshot_id VARCHAR(64) NOT NULL,
 budget_day DATE NOT NULL, outcome VARCHAR(16) NOT NULL DEFAULT '',
 PRIMARY KEY(owner,registry_id,attempt_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_snapshot_attempt_stats (
 hour_start DATETIME NOT NULL, registry_id VARCHAR(64) NOT NULL,
 outcome VARCHAR(16) NOT NULL, n BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(hour_start,registry_id,outcome)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
ALTER TABLE storage_snapshot_log ADD COLUMN resend_until DATETIME(6) NULL;
CREATE INDEX storage_snapshot_log_retention ON storage_snapshot_log(state,created_at);
INSERT IGNORE INTO storage_snapshot_streams(owner,registry_id,last_certified_cutoff,last_certified_revision,updated_at)
 SELECT l.owner,l.registry_id,l.created_at,CAST(JSON_UNQUOTE(JSON_EXTRACT(l.payload,'$.registryRevision')) AS SIGNED),UTC_TIMESTAMP(6)
 FROM storage_snapshot_log l
 WHERE l.state='sent' AND l.registry_id NOT IN ('kite-filexfer-v1','kite-session-files-v1')
 AND NOT EXISTS (SELECT 1 FROM storage_snapshot_log newer WHERE newer.owner=l.owner AND newer.registry_id=l.registry_id AND newer.state='sent' AND (newer.created_at>l.created_at OR (newer.created_at=l.created_at AND newer.snapshot_id>l.snapshot_id)));
UPDATE storage_snapshot_log SET state='superseded' WHERE state='pending' AND registry_id IN ('kite-filexfer-v1','kite-session-files-v1');
DELETE FROM storage_snapshot_builds WHERE registry_id IN ('kite-filexfer-v1','kite-session-files-v1');
