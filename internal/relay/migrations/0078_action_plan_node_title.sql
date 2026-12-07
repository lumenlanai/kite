-- v0.10.3：计划的每一步有自己的名字。
--
-- 此前界面上一步的名字就是 objective 的开头几十个字。领队写正文时会把限定语写在最前面
-- （「读取本行动在 Deerlight 中的当前原文、状态和已有证据，不以聊天记忆替代；同时…」），
-- 于是一份八步的计划在列表里长得几乎一模一样，谁也认不出哪步是哪步。名字改由领队单独起。
--
-- 存量行填 objective 的首行（截断），与 actionPlanNodeFallbackTitle 同一条兜底：
-- 老计划因此照旧能读、能展示，只是名字没有新计划那么讲究。
ALTER TABLE action_plan_nodes
  ADD COLUMN title VARCHAR(255) NOT NULL DEFAULT '' AFTER node_id;

UPDATE action_plan_nodes
   SET title = LEFT(SUBSTRING_INDEX(objective, '\n', 1), 120)
 WHERE title = '';
