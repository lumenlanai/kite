CREATE TABLE IF NOT EXISTS session_staged (
 session_id VARCHAR(191) NOT NULL,
 rev BIGINT UNSIGNED NOT NULL DEFAULT 0,
 mode VARCHAR(16) NOT NULL DEFAULT 'auto',
 owed TINYINT(1) NOT NULL DEFAULT 0,
 running TINYINT(1) NOT NULL DEFAULT 0,
 turn_seq BIGINT UNSIGNED NOT NULL DEFAULT 0,
 undo_state MEDIUMTEXT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY(session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS session_staged_items (
 session_id VARCHAR(191) NOT NULL,
 id VARCHAR(160) NOT NULL,
 state VARCHAR(8) NOT NULL,
 pos INT NOT NULL,
 text MEDIUMTEXT NOT NULL,
 attachments MEDIUMTEXT NULL,
 at_ms BIGINT NOT NULL DEFAULT 0,
 from_session VARCHAR(191) NOT NULL DEFAULT '',
 owner VARCHAR(191) NOT NULL DEFAULT '',
 source VARCHAR(16) NOT NULL DEFAULT '',
 edit_lease_until BIGINT NOT NULL DEFAULT 0,
 dispatched TINYINT(1) NOT NULL DEFAULT 1,
 PRIMARY KEY(session_id,id),
 KEY idx_staged_items_state (session_id,state,pos),
 KEY idx_staged_items_pending (dispatched,state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS session_staged_turns (
 session_id VARCHAR(191) NOT NULL,
 turn_key VARCHAR(191) NOT NULL,
 n BIGINT UNSIGNED NOT NULL,
 PRIMARY KEY(session_id,turn_key),
 KEY idx_staged_turns_n (session_id,n)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
