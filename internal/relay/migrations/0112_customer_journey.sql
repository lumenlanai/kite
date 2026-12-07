-- Content-free customer facts outlive removal of a machine. Account privacy
-- deletion uses a separate hashed fence; no foreign key points at machines.
CREATE TABLE IF NOT EXISTS journey_account_fences (
 user_hash CHAR(64) NOT NULL PRIMARY KEY,
 deleted BOOLEAN NOT NULL DEFAULT FALSE,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS journey_events (
 id VARCHAR(128) NOT NULL PRIMARY KEY,
 user_id VARCHAR(128) NOT NULL DEFAULT '',
 visit_id VARCHAR(128) NOT NULL DEFAULT '',
 machine_id VARCHAR(128) NOT NULL DEFAULT '',
 session_id VARCHAR(128) NOT NULL DEFAULT '',
 kind VARCHAR(32) NOT NULL,
 occurred_at DATETIME(6) NOT NULL,
 received_at DATETIME(6) NOT NULL,
 payload MEDIUMBLOB NOT NULL,
 payload_hash CHAR(64) NOT NULL,
 diagnostic_expires_at DATETIME(6) NULL,
 INDEX idx_journey_diagnostic_expiry (diagnostic_expires_at),
 INDEX idx_journey_user_time (user_id, received_at, id),
 INDEX idx_journey_time (received_at, id),
 INDEX idx_journey_visit (visit_id, received_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS journey_people (
 user_id VARCHAR(128) NOT NULL PRIMARY KEY,
 first_used_at DATETIME(6) NOT NULL,
 last_active_at DATETIME(6) NOT NULL,
 first_source BLOB NOT NULL,
 first_use_quality VARCHAR(32) NOT NULL DEFAULT 'observed',
 INDEX idx_journey_first_used (first_used_at, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS journey_visits (
 id VARCHAR(128) NOT NULL PRIMARY KEY,
 browser_hash CHAR(64) NOT NULL,
 user_id VARCHAR(128) NOT NULL DEFAULT '',
 created_at DATETIME(6) NOT NULL,
 last_seen_at DATETIME(6) NOT NULL,
 attribution BLOB NOT NULL,
 oauth_state_hash CHAR(64) NOT NULL DEFAULT '',
 claim_expires_at DATETIME(6) NULL,
 claimed_at DATETIME(6) NULL,
 claim_attribution BLOB NULL,
 INDEX idx_journey_browser_time (browser_hash, created_at),
 INDEX idx_journey_visits_time (created_at, id),
 INDEX idx_journey_visits_user (user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS journey_followups (
 user_id VARCHAR(128) NOT NULL PRIMARY KEY,
 status VARCHAR(32) NOT NULL,
 owner_id VARCHAR(128) NOT NULL DEFAULT '',
 detail BLOB NOT NULL,
 revision BIGINT UNSIGNED NOT NULL,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS journey_metadata (
 name VARCHAR(64) NOT NULL PRIMARY KEY,
 value_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
INSERT INTO journey_metadata (name, value_at) VALUES ('coverage_started_at', UTC_TIMESTAMP(6))
ON DUPLICATE KEY UPDATE name = name;

CREATE TABLE IF NOT EXISTS journey_browser_sessions (
 browser_hash CHAR(64) NOT NULL PRIMARY KEY,
 visit_id VARCHAR(128) NOT NULL DEFAULT '',
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
