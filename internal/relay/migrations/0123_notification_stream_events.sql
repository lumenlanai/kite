-- v0.14.6：通知推送流（GET /v1/notifications/stream）的持久事件日志。
--
-- 通知中心此前只在 WS 上「在线即推」三种帧（notification.new / unread-count / read-state），
-- 不在线就没有了——那对网页没问题（重连时重新拉列表），对要凭游标续传的只读推送流不够：
-- 断线期间的帧必须还在。这里把同一份帧载荷按账号记一条带游标的日志，推送流从它续传。
--
-- 只为最近连过推送流的账号记（heads.last_connected_at 在留存窗口内）：没用这条流的账号一行都不写。
-- 日志里有通知标题与正文的副本，按 created_at 与原通知同口径过期裁剪，副本活得不比原件久。
--
-- 游标按账号从 1 起连续递增，发号走 heads 行锁并持锁到提交（与委托事件推送流同一做法），
-- 读方看到的永远是无空洞前缀。dedupe_key 让同一条通知的 notification.new 只记一次。

CREATE TABLE IF NOT EXISTS notification_stream_heads (
  owner             VARCHAR(191) NOT NULL,
  last_cursor       BIGINT UNSIGNED NOT NULL,
  updated_at        DATETIME(6)  NOT NULL,
  last_connected_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS notification_stream_events (
  owner        VARCHAR(191) NOT NULL,
  cursor_id    BIGINT UNSIGNED NOT NULL,
  type         VARCHAR(48)  NOT NULL,
  dedupe_key   VARCHAR(191) NULL,
  payload_json JSON         NOT NULL,
  created_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, cursor_id),
  UNIQUE KEY uq_notification_stream_dedupe (owner, dedupe_key),
  KEY idx_notification_stream_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
