-- v0.16.4：行动记录里的成员动态固化。
--
-- agent_events 只留 7 天（给协调会话续等用），行动记录却是历史，要一直能看。行动结束时，把这条行动
-- 的成员动态按行动存一份：task_member_event_seals 是「已固化」的标记与统计（也让「固化过但是空」和
-- 「还没固化」分得开），task_member_events 是固化下来的事件，保留原游标，分页与线上流水一致。
-- 固化可重复执行：同一条行动再固化一次，是整条替换，不会写重。
-- 新表、不动旧表，旧版本不读它们。
CREATE TABLE IF NOT EXISTS task_member_event_seals (
  owner      VARCHAR(191) NOT NULL,
  task_id    VARCHAR(64)  NOT NULL,
  sealed_at  DATETIME(6)  NOT NULL,
  final      TINYINT(1)   NOT NULL DEFAULT 0,
  total      INT UNSIGNED NOT NULL DEFAULT 0,
  truncated  INT UNSIGNED NOT NULL DEFAULT 0,
  lost       TINYINT(1)   NOT NULL DEFAULT 0,
  PRIMARY KEY (owner, task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS task_member_events (
  owner                 VARCHAR(191) NOT NULL,
  task_id               VARCHAR(64)  NOT NULL,
  cursor_id             BIGINT UNSIGNED NOT NULL,
  kind                  VARCHAR(48)  NOT NULL,
  session_id            VARCHAR(160) NOT NULL DEFAULT '',
  dispatcher_session    VARCHAR(160) NOT NULL DEFAULT '',
  dispatcher_credential VARCHAR(160) NOT NULL DEFAULT '',
  payload_json          JSON         NOT NULL,
  created_at            DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, task_id, cursor_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
