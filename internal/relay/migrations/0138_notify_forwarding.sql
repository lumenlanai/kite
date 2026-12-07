-- KN notify 接入持久队列/迁移证据；主持确认 0138 可用（release 原至 0135）。
CREATE TABLE IF NOT EXISTS notify_forward_outbox (
 id VARCHAR(64) PRIMARY KEY,
 account_id VARCHAR(64) NOT NULL,
 dedupe_key VARCHAR(200) NULL,
 pending_dedupe_key VARCHAR(200) GENERATED ALWAYS AS (IF(done_at IS NULL,dedupe_key,NULL)) STORED,
 UNIQUE KEY notify_forward_dedupe (account_id,pending_dedupe_key),
 payload JSON NOT NULL,
 importing BOOLEAN NOT NULL DEFAULT FALSE,
 attempts INT NOT NULL DEFAULT 0,
 claim_token VARCHAR(36) NULL,
 lease_until DATETIME(6) NULL,
 next_at DATETIME(6) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 done_at DATETIME(6) NULL,
 dead_at DATETIME(6) NULL,
 last_error VARCHAR(100) NULL,
 notify_id VARCHAR(64) NULL,
 INDEX notify_forward_pending (done_at,next_at,created_at),
 INDEX notify_forward_owner (account_id,done_at,created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS notify_migration_accounts (
 run_id VARCHAR(100) NOT NULL,
 account_id VARCHAR(64) NOT NULL,
 migration_id VARCHAR(100) NOT NULL,
 direction VARCHAR(16) NOT NULL,
 source_cursor TEXT NULL,
 source_count BIGINT NOT NULL DEFAULT 0,
 checksum CHAR(64) NOT NULL,
 status VARCHAR(16) NOT NULL,
 verified_at DATETIME(6) NULL,
 PRIMARY KEY (run_id,account_id,direction)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS notify_legacy_state (
 retained_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 INDEX notify_retained_time (retained_at),
 account_id VARCHAR(64) NOT NULL,
 notification_id VARCHAR(64) NOT NULL,
 notify_id VARCHAR(64) NOT NULL,
 version BIGINT UNSIGNED NOT NULL,
 handled_at DATETIME(6) NULL,
 revoked_at DATETIME(6) NULL,
 expires_at DATETIME(6) NULL,
 source JSON NULL,
 PRIMARY KEY (account_id,notification_id),
 UNIQUE KEY notify_state_id (account_id,notify_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS notify_proxy_cursors (
 account_id VARCHAR(64) PRIMARY KEY,
 notify_cursor TEXT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS notify_authority_accounts (
 account_id VARCHAR(64) PRIMARY KEY,
 authority VARCHAR(16) NOT NULL,
 run_id VARCHAR(100) NULL,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS notify_migration_runs (
 migration_id VARCHAR(100) PRIMARY KEY,
 migration_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS notify_proxy_receipts (
 account_id VARCHAR(64) NOT NULL,
 request_key CHAR(64) NOT NULL,
 selection_hash CHAR(64) NOT NULL,
 snapshot JSON NOT NULL,
 created_at DATETIME(6) NOT NULL,
 INDEX notify_receipt_created (created_at),
 PRIMARY KEY(account_id,request_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS notify_legacy_cursors (
 account_id VARCHAR(64) NOT NULL,
 notification_id VARCHAR(64) NOT NULL,
 selection VARCHAR(80) NOT NULL,
 notify_cursor TEXT NOT NULL,
 page_offset INT NOT NULL,
 created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 INDEX notify_cursor_created (created_at),
 PRIMARY KEY(account_id,notification_id,selection)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS notify_announcement_deliveries (
 retained_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 INDEX notify_retained_time (retained_at),
 account_id VARCHAR(64) NOT NULL,
 announcement_id VARCHAR(191) NOT NULL,
 notification_id VARCHAR(64) NOT NULL,
 payload JSON NOT NULL,
 importing BOOLEAN NOT NULL,
 PRIMARY KEY(account_id,announcement_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- First import freezes immutable wire fields; later shadow reads change state only.
CREATE TABLE IF NOT EXISTS notify_import_payloads (
 retained_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 INDEX notify_retained_time (retained_at),
 account_id VARCHAR(64) NOT NULL,
 notification_id VARCHAR(64) NOT NULL,
 payload JSON NOT NULL,
 PRIMARY KEY(account_id,notification_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Kite business facts are synchronous and independent of the best-effort
-- rollback projection; debug merge/dedupe never depends on that projection.
CREATE TABLE IF NOT EXISTS notify_business_notifications LIKE notifications;

ALTER TABLE notify_business_notifications ADD INDEX notify_business_created (created_at), ADD COLUMN notification_read_at DATETIME(6) NULL, ADD INDEX notify_business_read (notification_read_at);
