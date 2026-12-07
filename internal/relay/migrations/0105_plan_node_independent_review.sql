-- v0.10.27 plan06：把「这一步是不是独立审查」记成计划节点自己的事实。
--
-- 领队一直在契约里声明 independentReview（[v0.10.20 A6] 起），而 relay 只用它判过一次
-- 「这一步该不该派执行体」，从没落库。后果是收报告那一层分不出「这份 review_decision
-- 是审查节点给的结论」还是「一个普通执行体顺手填的」：
-- 2026-09-03 生产实撞，一个非审查节点在报告尾块里填了 review_decision=changes，
-- relay 原样收下，领队据此把别的步骤判成「被评审判不合格」。
ALTER TABLE action_plan_nodes
  ADD COLUMN independent_review TINYINT(1) NOT NULL DEFAULT 0 AFTER code_project_id;
