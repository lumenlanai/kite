-- v0.9.8：委托事件回调由进程内 best-effort goroutine 升级为 durable outbox。
--
-- 事件与 outbox intent 在同一事务提交；relay 崩溃、滚动发布、网络抖动都不会把已承诺的
-- 回调永久丢掉。回调密钥和 URL 仍只存在于部署登记表，绝不落业务表。

CREATE TABLE IF NOT EXISTS delegate_callback_outbox (
  owner          VARCHAR(191) NOT NULL,
  task_id        VARCHAR(64)  NOT NULL,
  event_seq      BIGINT UNSIGNED NOT NULL,
  app_id         VARCHAR(64)  NOT NULL,
  status         VARCHAR(16)  NOT NULL DEFAULT 'pending',
  attempts       INT UNSIGNED NOT NULL DEFAULT 0,
  available_at   DATETIME(6)  NOT NULL,
  lease_owner    VARCHAR(64)  NULL,
  lease_until    DATETIME(6)  NULL,
  last_error     VARCHAR(255) NULL,
  error_code     VARCHAR(64)  NULL,
  created_at     DATETIME(6)  NOT NULL,
  updated_at     DATETIME(6)  NOT NULL,
  delivered_at   DATETIME(6)  NULL,
  dead_at        DATETIME(6)  NULL,
  PRIMARY KEY (owner, task_id, event_seq, app_id),
  KEY idx_delegate_callback_claim (status, available_at, created_at),
  CONSTRAINT fk_delegate_callback_event
    FOREIGN KEY (owner, task_id, event_seq)
    REFERENCES delegate_task_events(owner, task_id, seq) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
