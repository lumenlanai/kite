-- Additive, old binaries ignore these tables. Text is required to resend after a relay restart.
-- owner is the authenticated sender and private draft owner.
-- recipient is the immutable session event account.
CREATE TABLE IF NOT EXISTS session_deliveries (
 owner VARCHAR(191) NOT NULL,
 recipient VARCHAR(191) NOT NULL,
 session_id VARCHAR(191) NOT NULL,
 delivery_id VARCHAR(160) NOT NULL,
 source VARCHAR(40) NOT NULL,
 text_hash CHAR(64) NOT NULL,
 text MEDIUMTEXT NOT NULL,
 state VARCHAR(24) NOT NULL,
 outcome VARCHAR(24) NOT NULL DEFAULT '',
 reason VARCHAR(80) NOT NULL DEFAULT '',
 generation VARCHAR(191) NOT NULL DEFAULT '',
 draft_rev BIGINT UNSIGNED NULL,
 attempts INT UNSIGNED NOT NULL DEFAULT 0,
 event_cursor BIGINT UNSIGNED NOT NULL DEFAULT 0,
 offered_cursor BIGINT UNSIGNED NOT NULL DEFAULT 0,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY(owner,session_id,delivery_id),
 KEY idx_session_deliveries_pending(state,updated_at),
 KEY idx_session_deliveries_recipient(recipient,session_id,state,event_cursor),
 KEY idx_session_deliveries_offer(recipient,session_id,state,offered_cursor),
 KEY idx_session_deliveries_session(session_id,state,created_at,delivery_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
