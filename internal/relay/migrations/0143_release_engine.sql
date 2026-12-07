-- v0.17.0 牵线 D1：服务端发布推进器。
-- 五张新表，纯加法：不改任何既有表，旧版本 relay 与本迁移并存。
-- 三条唯一性由数据库兜底（生成列 + 唯一索引）：
--   同账号同产品只有一个进行中的发布 / 同里程碑只有一个已上线 / 全局只有一个持有生产锁。

CREATE TABLE IF NOT EXISTS release_profiles (
 owner VARCHAR(191) NOT NULL,
 product VARCHAR(64) NOT NULL,
 profile_json JSON NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (owner, product)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS release_quotes (
 id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 product VARCHAR(64) NOT NULL,
 quote_json JSON NOT NULL,
 created_at DATETIME(6) NOT NULL,
 expires_at DATETIME(6) NOT NULL,
 PRIMARY KEY (id),
 KEY idx_release_quotes_owner (owner, product, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS release_runs (
 id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 product VARCHAR(64) NOT NULL,
 quote_id VARCHAR(64) NOT NULL,
 milestone_key VARCHAR(191) NOT NULL,
 state VARCHAR(32) NOT NULL,
 holds_lock TINYINT(1) NOT NULL DEFAULT 0,
 queued_at DATETIME(6) NULL,
 revision BIGINT UNSIGNED NOT NULL,
 run_json JSON NOT NULL,
 created_at DATETIME(6) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 active_key VARCHAR(300) GENERATED ALWAYS AS (IF(state IN ('awaiting_confirm','queued','running','paused','rolling_back','rollback_required'), CONCAT(owner,'|',product), NULL)) STORED,
 released_key VARCHAR(500) GENERATED ALWAYS AS (IF(state = 'released', CONCAT(owner,'|',product,'|',milestone_key), NULL)) STORED,
 lock_slot TINYINT GENERATED ALWAYS AS (IF(holds_lock = 1, 1, NULL)) STORED,
 PRIMARY KEY (id),
 UNIQUE KEY uq_release_run_quote (owner, quote_id),
 UNIQUE KEY uq_release_run_active (active_key),
 UNIQUE KEY uq_release_run_released (released_key),
 UNIQUE KEY uq_release_run_lock (lock_slot),
 KEY idx_release_runs_owner (owner, product, created_at),
 KEY idx_release_runs_queue (state, queued_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS release_stage_runs (
 run_id VARCHAR(64) NOT NULL,
 stage VARCHAR(32) NOT NULL,
 attempt INT NOT NULL,
 job_id VARCHAR(64) NOT NULL,
 reject_code VARCHAR(64) NOT NULL DEFAULT '',
 state VARCHAR(16) NOT NULL,
 exit_code INT NOT NULL DEFAULT 0,
 summary VARCHAR(512) NOT NULL DEFAULT '',
 started_at DATETIME(6) NULL,
 finished_at DATETIME(6) NULL,
 PRIMARY KEY (run_id, stage, attempt)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS release_events (
 id BIGINT NOT NULL AUTO_INCREMENT,
 run_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 seq INT NOT NULL,
 occurred_at DATETIME(6) NOT NULL,
 kind VARCHAR(32) NOT NULL,
 stage VARCHAR(32) NOT NULL DEFAULT '',
 message VARCHAR(1024) NOT NULL,
 actor VARCHAR(191) NOT NULL DEFAULT '',
 source_key VARCHAR(191) NULL,
 ledger_state VARCHAR(8) NOT NULL DEFAULT '',
 PRIMARY KEY (id),
 UNIQUE KEY uq_release_event_seq (run_id, seq),
 UNIQUE KEY uq_release_event_src (run_id, source_key),
 KEY idx_release_events_ledger (ledger_state, id),
 KEY idx_release_events_owner (owner, run_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
