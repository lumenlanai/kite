-- v0.14.7：智能体可等待的事件日志（鹿灯 1.30.4 F15）。
--
-- 协调的智能体会话派出子会话后，子会话做完一轮、停下来等人、结束了，或它关心的待决项被用户答复，
-- 都没有办法叫醒它。wait_events 长轮询读这份日志：有就立即返回，没有就等到上限返回可续的游标。
--
-- 游标按账号从 1 起连续递增，发号走 heads 行锁并持锁到提交（与通知推送流、委托事件推送流同一做法），
-- 读方按 cursor>since 取永远是无空洞前缀。dedupe_key 让同一件事（例如同一次阻塞翻转被两条路径报到）
-- 只记一次。留存 7 天，按 created_at 裁剪。
CREATE TABLE IF NOT EXISTS agent_event_heads (
  owner       VARCHAR(191) NOT NULL,
  last_cursor BIGINT UNSIGNED NOT NULL,
  updated_at  DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_events (
  owner                 VARCHAR(191) NOT NULL,
  cursor_id             BIGINT UNSIGNED NOT NULL,
  kind                  VARCHAR(48)  NOT NULL,
  session_id            VARCHAR(160) NOT NULL DEFAULT '',
  decision_id           VARCHAR(160) NOT NULL DEFAULT '',
  dispatcher_session    VARCHAR(160) NOT NULL DEFAULT '',
  dispatcher_credential VARCHAR(160) NOT NULL DEFAULT '',
  asker_credential      VARCHAR(160) NOT NULL DEFAULT '',
  dedupe_key            VARCHAR(191) NULL,
  payload_json          JSON         NOT NULL,
  created_at            DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, cursor_id),
  UNIQUE KEY uq_agent_events_dedupe (owner, dedupe_key),
  KEY idx_agent_events_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
