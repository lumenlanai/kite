-- v0.9.5 plan 04：行动多一档「给人读的那一段」。
--
-- 标题位（title，48 字硬上限）与机读任务书（objective）之间此前没有位置放「这件事要做什么、
-- 做完什么样」。渲染层只能从机读载荷里截前三行凑一段人话，截得再好也只是凑。
--
-- 只加一列、可空：存量行读成空串，渲染层沿用收敛兜底，旧调用方一个字不改。
ALTER TABLE action_projects
  ADD COLUMN brief VARCHAR(1024) NULL AFTER delegate_display_name;
