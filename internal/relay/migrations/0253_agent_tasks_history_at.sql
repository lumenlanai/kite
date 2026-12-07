-- v0.27.1 回看 C4：已结束会话的历史排序键。
-- 结束时间（ended_at）是事实，打开动作不改它；历史分组要按「最近打开」排，所以单开一列。
-- 打开时写当前时刻，结束时与 ended_at 同值写入，继续时不动。
-- 索引用普通升序 (owner, history_at, id)：查询同向倒扫（MySQL 8.0.13 倒序索引配 OR 游标会丢并列行，见 0188）。
-- 只加列与索引，不写数据：旧行 history_at 为空时一律按 ended_at 读（COALESCE），语义与回填一致，
-- 且迁移保持纯加法（发布前演练要求可安全退回，见 scripts/release_migration_compat.py）。
ALTER TABLE agent_tasks ADD COLUMN history_at DATETIME(6) NULL;

CREATE INDEX idx_agent_tasks_owner_history ON agent_tasks (owner, history_at, id);
