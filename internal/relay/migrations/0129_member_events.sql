-- AD v0.14.12: task notification policy; facts remain in agent_events.
CREATE TABLE IF NOT EXISTS agent_task_event_prefs (
 owner VARCHAR(191) NOT NULL,
 task_id VARCHAR(64) NOT NULL,
 prefs_json JSON NOT NULL,
 PRIMARY KEY (owner, task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_member_notice_queue (
 owner VARCHAR(191) NOT NULL,
 recipient VARCHAR(160) NOT NULL,
 member VARCHAR(160) NOT NULL,
 cursor_id BIGINT UNSIGNED NOT NULL,
 event_json JSON NOT NULL,
 status VARCHAR(32) NOT NULL DEFAULT 'pending',
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (owner,recipient,member),
 KEY idx_member_notice_pending (status,updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
