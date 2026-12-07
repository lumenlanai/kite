-- Legacy title provenance is unknown: keep existing titles protected.
ALTER TABLE sessions ADD COLUMN title_source VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE action_plans ADD COLUMN op_notes_json JSON NULL;
CREATE TABLE IF NOT EXISTS action_handoff_requests (
 id VARCHAR(191) NOT NULL PRIMARY KEY,
 owner VARCHAR(191) NOT NULL,
 task_id VARCHAR(191) NOT NULL,
 payload JSON NOT NULL,
 expires_at DATETIME(6) NOT NULL,
 fallback_at DATETIME(6) NULL,
 claimed_until DATETIME(6) NULL,
 KEY idx_handoff_owner_task (owner,task_id),
 KEY idx_handoff_fallback (fallback_at,claimed_until),
 KEY idx_handoff_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
