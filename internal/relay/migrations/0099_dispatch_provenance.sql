-- v0.10.23：每一次派发都留下可对账的依据——当时依据的计划修订号，以及计划在那一版里
-- 声明的目标。排查者不必翻历史计划就能回答「为什么是这一家」。
--
-- 2026-09-02 的教训：一场行动的节点在第 1 版计划里推荐 claude、第 2 版被领队自己改成
-- opencode，而投影只返回最新计划——事后只看得到「实际是 opencode」，看不到当时声明的是谁，
-- 于是「照计划派的」与「静默换路由」两种情形从证据上分不开。
ALTER TABLE work_orders
  ADD COLUMN plan_revision BIGINT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN planned_machine VARCHAR(256) NOT NULL DEFAULT '',
  ADD COLUMN planned_agent VARCHAR(128) NOT NULL DEFAULT '';

ALTER TABLE action_attempt_receipts
  ADD COLUMN plan_revision BIGINT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN planned_machine VARCHAR(256) NOT NULL DEFAULT '',
  ADD COLUMN planned_agent VARCHAR(128) NOT NULL DEFAULT '';
