-- v0.10.5：默认领队也要能选模型与思考深度。
--
-- 缘由（2026-08-22 用户复核）：领队和执行体常常是**同一家 CLI**，但要的东西不一样——
-- 领队读懂意图、拆计划，值得用高级模型；执行体只负责把一步做完，轻量模型又快又省。
-- 此前只有束策略里的「机器 × 智能体」能配模型，领队那一栏只有机器与智能体，
-- 于是领队永远跑那家 CLI 的默认模型，用户想分开配也配不了。
--
-- 值是**目标 CLI 自己那套**（claude 收别名或全名、codex 收它的模型 ID），relay 不认识
-- 也不校验，只原样传到目标机——与 action_plan_nodes.model / effort 同一口径。
-- 空 = 没要求，按那台机器上它自己的默认跑（存量账号读出来就是空，行为一字不改）。
ALTER TABLE orchestrator_profiles
  ADD COLUMN lead_model  VARCHAR(128) NOT NULL DEFAULT '',
  ADD COLUMN lead_effort VARCHAR(64)  NOT NULL DEFAULT '';
