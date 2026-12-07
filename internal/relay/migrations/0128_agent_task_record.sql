-- v0.14.11：陪同行动的结束与留痕。
--
-- agent_tasks 加结束信息：谁、什么时候、为什么结束，以及结束时写下的行动记录（收尾记录、产出）。
-- agent_task_members：行动里每个对话的快照。对话本身在 sessions 表，平时直接读；会话被移除（用户移除、
-- 机器移除时清会话）之前以及结束行动时写一份进来——此前对话一被移除，行动记录就跟着没了。
-- removed_at 一旦写过就不再被抹掉。
ALTER TABLE agent_tasks ADD COLUMN ended_at DATETIME(6) NULL;
ALTER TABLE agent_tasks ADD COLUMN end_reason VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE agent_tasks ADD COLUMN end_note VARCHAR(2000) NOT NULL DEFAULT '';
ALTER TABLE agent_tasks ADD COLUMN ended_by VARCHAR(16) NOT NULL DEFAULT '';
ALTER TABLE agent_tasks ADD COLUMN record_json MEDIUMTEXT NULL;

CREATE TABLE IF NOT EXISTS agent_task_members (
  task_id          VARCHAR(64)   NOT NULL,
  session_id       VARCHAR(160)  NOT NULL,
  owner            VARCHAR(191)  NOT NULL,
  role             VARCHAR(16)   NOT NULL DEFAULT '',
  machine_id       VARCHAR(160)  NOT NULL DEFAULT '',
  machine_name     VARCHAR(400)  NOT NULL DEFAULT '',
  agent            VARCHAR(128)  NOT NULL DEFAULT '',
  workspace        VARCHAR(4000) NOT NULL DEFAULT '',
  title            VARCHAR(800)  NOT NULL DEFAULT '',
  goal             VARCHAR(800)  NOT NULL DEFAULT '',
  started_at       DATETIME(6)   NOT NULL,
  ended_at         DATETIME(6)   NULL,
  end_code         VARCHAR(64)   NOT NULL DEFAULT '',
  last_notice_json VARCHAR(4000) NULL,
  removed_at       DATETIME(6)   NULL,
  updated_at       DATETIME(6)   NOT NULL,
  PRIMARY KEY (task_id, session_id),
  KEY idx_agent_task_members_owner (owner, task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
