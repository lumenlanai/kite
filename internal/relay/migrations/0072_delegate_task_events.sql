-- v0.9.1 plan 08：委托任务的进度事件流（契约 §2.3）。
--
-- 调用方要的是「现在到哪一步了」，不是「结束了没有」。只在终态或异常回调，调用方就只能
-- 在中间那段时间里盲等——而恰恰是中间那段最需要知情。
--
-- 序号在任务内单调递增：调用方按 (taskId, seq) 去重、发现空洞用 events?since= 补。
-- 幂等键保证重放与崩溃恢复不会产生两条同样的事件。
--
-- 这里**不引用** delegated_tasks 做外键：委托任务的持久层与行动运行时是两套存储，
-- 跨库外键会把它们焊死。清理靠账号清空与任务归档路径。

CREATE TABLE IF NOT EXISTS delegate_task_events (
  owner           VARCHAR(191) NOT NULL,
  task_id         VARCHAR(64)  NOT NULL,
  seq             BIGINT UNSIGNED NOT NULL,
  type            VARCHAR(32)  NOT NULL,
  payload_json    JSON NULL,
  idempotency_key VARCHAR(191) NOT NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, task_id, seq),
  UNIQUE KEY uq_delegate_event_idem (owner, task_id, idempotency_key),
  KEY idx_delegate_event_created (owner, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 行动上的**结构化**委托来源（契约 §2.2）。
--
-- managed 建出来的行动会和用户自己起的并排出现在行动列表里，必须一眼看出是谁委托的。
-- 此前只能把产品名拼进标题字符串——那既没法本地化，也没法让界面渲染成徽标或筛选项。
-- 存量行动这两列为 NULL（用户自己起的，本来就没有来源）。
ALTER TABLE action_projects
  ADD COLUMN delegate_app_id       VARCHAR(64)  NULL AFTER resource_wait_attempts,
  ADD COLUMN delegate_display_name VARCHAR(191) NULL AFTER delegate_app_id;
