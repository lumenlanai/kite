-- 派发会话可选模型：陪同行动记下主对话用的模型（派发会话可选模型）。
--
-- 与 0131 的 effort 同一用法：交接时新开的继任主对话沿用同一个模型（model 为空 = 智能体默认）；
-- 行动记录据此回显生效配置。只由「新建行动 · 陪同」这条经过可选清单校验的路写入；
-- 派发自动建的任务、老数据此列为空：交接按智能体默认起（与此前行为一致）。
-- 取值是模型的原名（各家 CLI 自己的写法，如 sonnet / gpt-5.5），最长 80 字节（wire.ModelValueMaxLen）。
ALTER TABLE agent_tasks ADD COLUMN model VARCHAR(80) NOT NULL DEFAULT '';
