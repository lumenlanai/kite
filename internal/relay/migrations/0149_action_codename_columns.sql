-- 牵线 J1：行动代号、定稿与续接（鹿灯 1.4.4.7）。
--
-- agent_tasks：代号行动的新列（一条 ALTER 加完，对大表只重建一次）。DDL 在迁移里带 5 秒元数据锁等待上限并退避重试（最多 12 次）。
-- 回退提示：回退到不认识这些列的旧二进制后，旧版空行动扫描会把没人主持的代号行动当成「会话全没了」而结束它——回退前先确认没有这类行动。
-- agent_tasks 的列：codename 为空 = 普通陪同行动，其余列对它不起作用。
--   codename / codename_key：展示写法与规范化后的比较键；唯一性由 agent_task_codenames（0150）的主键保证。
--   state：draft 定稿未启动 / active 进行中 / unhosted 没人主持 / ended 已结束（空 = 老行动，沿用现算）。
--   dossier_rev：档案修订号，所有档案写入按它做 CAS。
--   notice_cursor：成员事件已经交给主对话的游标；unhosted_at / unhosted_reminded_at：没人主持的起点与 24 小时提醒。
--   deleted_at：草稿软删除。
-- sessions.task_lane：会话属于行动的哪一路；agent_decisions.task_id：发问会话所属的行动（答复要跟着主持走）。
ALTER TABLE agent_tasks
  ADD COLUMN codename VARCHAR(64) NOT NULL DEFAULT '',
  ADD COLUMN codename_key VARCHAR(128) NOT NULL DEFAULT '',
  ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT '',
  ADD COLUMN brief VARCHAR(600) NOT NULL DEFAULT '',
  ADD COLUMN goal_doc_path VARCHAR(255) NOT NULL DEFAULT '',
  ADD COLUMN launch_json TEXT NULL,
  ADD COLUMN dossier_rev BIGINT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN notice_cursor BIGINT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN unhosted_at DATETIME(6) NULL,
  ADD COLUMN unhosted_reminded_at DATETIME(6) NULL,
  ADD COLUMN deleted_at DATETIME(6) NULL;
ALTER TABLE sessions ADD COLUMN task_lane VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE agent_decisions ADD COLUMN task_id VARCHAR(64) NOT NULL DEFAULT '';
CREATE INDEX idx_agent_decisions_task ON agent_decisions (owner, task_id);
