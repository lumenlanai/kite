-- v0.14.8：陪同行动（主对话 + 它派出的任务对话 + 交接记录）。
--
-- agent_tasks：一个陪同行动。main_session_id 是此刻主持它的那个会话；换人只走 CAS（见 SetTaskMain）。
-- agent_task_handoffs：每次交接一行（谁交给谁、谁发起、交接说明由谁写、交接说明原文），行动记录的时间线用。
-- sessions.task_id / task_role：会话属于哪个任务、什么角色（main 主对话 / member 任务对话 / former 交接前的主对话）。
-- sessions.last_notice_json：智能体最近一次给用户的进展。此前只在内存里，relay 一重启，已结束行动的记录就丢了这一句。
--
-- 🔴 relay 权威：任务由 relay 建（会话第一次派出任务对话 / 新建行动 · 陪同），调用方自报的不作数。
CREATE TABLE IF NOT EXISTS agent_tasks (
  id              VARCHAR(64)  NOT NULL,
  owner           VARCHAR(191) NOT NULL,
  title           VARCHAR(800) NOT NULL DEFAULT '',
  main_session_id VARCHAR(160) NOT NULL DEFAULT '',
  created_at      DATETIME(6)  NOT NULL,
  updated_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_tasks_owner (owner, updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_handoffs (
  id              BIGINT       NOT NULL AUTO_INCREMENT,
  task_id         VARCHAR(64)  NOT NULL,
  owner           VARCHAR(191) NOT NULL,
  from_session_id VARCHAR(160) NOT NULL DEFAULT '',
  to_session_id   VARCHAR(160) NOT NULL DEFAULT '',
  by_kind         VARCHAR(16)  NOT NULL,
  brief_source    VARCHAR(16)  NOT NULL,
  brief           MEDIUMTEXT   NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_task_handoffs_task (task_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE sessions ADD COLUMN task_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN task_role VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN last_notice_json VARCHAR(4000) NULL;
