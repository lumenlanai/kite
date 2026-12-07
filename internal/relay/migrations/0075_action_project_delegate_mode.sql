-- v0.9.6：保留通用委托声明的 direct / route / managed 模式。
--
-- 三种模式一直共用内部 ActionProject / WorkOrder 运行图，过去却没有把模式落下来。结果是 route
-- 也被行动中心当成 managed 展示、参与红点与决策提醒。NULL 代表用户自建行动或升级前存量；新委托
-- 必须写入明确模式。只有 managed 是用户可见的一等行动。
ALTER TABLE action_projects
  ADD COLUMN delegate_mode VARCHAR(16) NULL AFTER delegate_display_name;

-- 存量 managed 在落地计划后一定有 action_plans；没有计划的旧委托只能确定为一次性内部运行图。
-- `single` 是迁移态：隐藏于行动中心；同一幂等请求重放时再升级为调用方声明的 direct / route。
UPDATE action_projects p
   SET delegate_mode = CASE
     WHEN EXISTS (
       SELECT 1 FROM action_plans ap
        WHERE ap.owner=p.owner AND ap.project_id=p.id
     ) THEN 'managed'
     ELSE 'single'
   END
 WHERE p.delegate_app_id IS NOT NULL AND p.delegate_mode IS NULL;
