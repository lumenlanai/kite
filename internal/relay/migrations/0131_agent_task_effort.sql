-- v0.14.13：陪同行动记下主对话用的智能体与思考深度。
--
-- 交接时新开的继任主对话沿用同一个深度（effort 为空 = 智能体默认）；行动记录据此回显生效配置。
-- 只由「新建行动 · 陪同」这条经过可选清单校验的路写入；派发自动建的任务两列留空。
-- 老数据两列为空：交接按智能体默认起（与此前行为一致）。
--
-- 编号 0131：v0.15.0 线（feat/v0150-desk-devices 等分支）已有 0130_desktop_devices.sql。账本按文件名记（schema_migrations.version），
-- 两个 0130 本身不会互相顶掉，但同号不同内容日后排查容易认错，所以这里直接跳到 0131。
-- 一条 ALTER 加两列：MySQL DDL 隐式提交，分两条时可能只加上一列、账本却没记，重跑撞「列已存在」。
ALTER TABLE agent_tasks ADD COLUMN agent VARCHAR(64) NOT NULL DEFAULT '', ADD COLUMN effort VARCHAR(40) NOT NULL DEFAULT '';
