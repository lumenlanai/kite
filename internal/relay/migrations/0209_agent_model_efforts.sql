-- C49：OpenCode 2.x 的思考深度按模型给（model → variants），随模型清单一起缓存。
--
-- 已有的 models_json / efforts_json 不动：扁平 efforts 仍供 claude / codex 使用；
-- 新列只给「深度依赖所选模型」的智能体（当前 opencode）。历史行留 NULL，读取时按空处理。
ALTER TABLE agent_run_options ADD COLUMN model_efforts_json JSON NULL;
