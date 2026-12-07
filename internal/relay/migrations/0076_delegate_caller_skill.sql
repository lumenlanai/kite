-- v0.9.7：通用委托调用方可声明一份私有 Skill，route / direct / managed 共用。
--
-- Skill 会进入领队与执行体提示词，但不会出现在普通 API、行动 UI、回调、事件流或调用审计中。
-- 两列都可空，保证旧调用方与存量行动无须迁移数据。
ALTER TABLE action_projects
  ADD COLUMN caller_skill LONGTEXT NULL AFTER brief;

ALTER TABLE work_orders
  ADD COLUMN caller_skill LONGTEXT NULL AFTER objective;
