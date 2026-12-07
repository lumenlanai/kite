-- v0.14.6：委托事件推送流（契约 §2.3「送达方式」）。
--
-- 有的调用方没有公网可达的 https 接收地址（装在用户桌面上的应用），签名回调送不到它手上。
-- 它改为自己连上 GET /v1/delegate/events/stream 收推送；断线后凭**应用级游标**续传。
--
-- 游标与事件在同一笔事务里分配，发号走 heads 行锁：同一 (owner, app) 的两笔追加串行提交，
-- 于是「看得见的游标」永远是一段无空洞的前缀——读方按 cursor>since 取，不会因为提交先后
-- 错位而跳过一条。只有登记为 delivery=stream 的应用才写这两张表，回调应用的写路径不变。

CREATE TABLE IF NOT EXISTS delegate_app_event_heads (
  owner       VARCHAR(191) NOT NULL,
  app_id      VARCHAR(64)  NOT NULL,
  last_cursor BIGINT UNSIGNED NOT NULL,
  updated_at  DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, app_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS delegate_app_events (
  owner      VARCHAR(191) NOT NULL,
  app_id     VARCHAR(64)  NOT NULL,
  app_cursor BIGINT UNSIGNED NOT NULL,
  task_id    VARCHAR(64)  NOT NULL,
  event_seq  BIGINT UNSIGNED NOT NULL,
  created_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, app_id, app_cursor),
  UNIQUE KEY uq_delegate_app_event (owner, task_id, event_seq),
  CONSTRAINT fk_delegate_app_event
    FOREIGN KEY (owner, task_id, event_seq)
    REFERENCES delegate_task_events(owner, task_id, seq) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
