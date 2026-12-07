-- 草稿的先后依赖：一条草稿可以等另一条行动结束、等知更里程碑关闭、等知更某条判据达成。
-- notice_attempts：「可以启动了」通知连续写失败的次数（落库，重启不清零）；达到上限后放弃并把 notified_at 一并结清。
-- dep_id 由依赖内容推出（同一条草稿重复添加同一个依赖只留一行）；notified_at 记下「已满足」通知是否发过，通知只发一次。
CREATE TABLE IF NOT EXISTS action_dependencies (
  owner VARCHAR(191) NOT NULL,
  task_id VARCHAR(64) NOT NULL,
  dep_id VARCHAR(40) NOT NULL,
  kind VARCHAR(16) NOT NULL,
  target_task_id VARCHAR(64) NOT NULL DEFAULT '',
  robin_project_id VARCHAR(160) NOT NULL DEFAULT '',
  milestone_id VARCHAR(160) NOT NULL DEFAULT '',
  criterion_code VARCHAR(64) NOT NULL DEFAULT '',
  label VARCHAR(400) NOT NULL DEFAULT '',
  created_at DATETIME(6) NOT NULL,
  notified_at DATETIME(6) NULL,
  notice_attempts INT NOT NULL DEFAULT 0,
  PRIMARY KEY (owner, task_id, dep_id),
  KEY idx_action_dep_target (owner, kind, target_task_id),
  KEY idx_action_dep_waiting (notified_at, owner, task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
