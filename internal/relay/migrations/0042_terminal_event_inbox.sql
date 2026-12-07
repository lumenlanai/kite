-- 0042 · daemon P0 终态事件可靠收件箱。
--
-- delivery_id 把 session_events 与 daemon 磁盘 outbox 的稳定投递 ID 关联起来：NULL
-- 保持旧事件兼容；非 NULL 时同一会话同一投递只落一次。terminal_event_inbox 在
-- ACK 前持久化原始帧，processing lease 让 relay 重启/多实例时可安全续跑。
ALTER TABLE session_events ADD COLUMN delivery_id VARCHAR(191) NULL;

ALTER TABLE session_events ADD COLUMN generation VARCHAR(191) NULL;

ALTER TABLE session_events
ADD UNIQUE INDEX uniq_session_events_delivery (session_id, delivery_id), ALGORITHM=INPLACE, LOCK=NONE;

ALTER TABLE session_events
ADD INDEX idx_session_events_generation (session_id, type, generation), ALGORITHM=INPLACE, LOCK=NONE;

CREATE TABLE IF NOT EXISTS terminal_event_inbox (
  machine_id    VARCHAR(191) NOT NULL,
  delivery_id   VARCHAR(191) NOT NULL,
  session_id    VARCHAR(191) NOT NULL,
  session_seq   BIGINT NOT NULL,
  type          VARCHAR(64) NOT NULL,
  frame         JSON NOT NULL,
  payload_sha   CHAR(64) NOT NULL,
  status        VARCHAR(16) NOT NULL DEFAULT 'pending',
  attempts      INT UNSIGNED NOT NULL DEFAULT 0,
  available_at  DATETIME(6) NOT NULL,
  lease_owner   VARCHAR(191) NULL,
  lease_until   DATETIME(6) NULL,
  last_error    TEXT NULL,
  received_at   DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  applied_at    DATETIME(6) NULL,
  PRIMARY KEY (machine_id, delivery_id),
  UNIQUE KEY uniq_terminal_inbox_session_seq (machine_id, session_id, session_seq),
  KEY idx_terminal_inbox_ready (status, available_at, lease_until, received_at),
  KEY idx_terminal_inbox_session_status (machine_id, session_id, status, session_seq),
  KEY idx_terminal_inbox_stale (status, received_at),
  KEY idx_terminal_inbox_applied_retention (status, applied_at),
  KEY idx_terminal_inbox_dead_retention (status, updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
