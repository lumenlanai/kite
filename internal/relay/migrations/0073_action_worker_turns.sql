-- v0.9.1 plan 09：执行智能体的过程留存（P5 / 拍板事项 2）。
--
-- 在此之前，执行智能体干了什么只存在于直播通道里：人不在那一刻盯着，就再也看不到了。
-- 行动跑完只剩一份最终报告，中间那几轮「它当时在想什么、试了什么、为什么改主意」全部消失——
-- 而验收时最需要的恰恰是这一段。
--
-- 留的是**可读的过程**（每一轮的阶段性结论），不是把每一个终端字节都存下来：
--   - 终端字节是有状态序列，半路截取回放就是花屏，存了也没用；
--   - 逐字节留存会让归档体量随会话时长线性膨胀，为一个不存在的需求改全局保留策略。
--
-- 只对**行动的执行智能体**开，普通会话维持现状。留存挂在工单下，外键随行动一起清干净，
-- 不留孤儿。

CREATE TABLE IF NOT EXISTS action_worker_turns (
  owner           VARCHAR(191) NOT NULL,
  project_id      VARCHAR(64)  NOT NULL,
  work_order_id   VARCHAR(64)  NOT NULL,
  attempt         INT UNSIGNED NOT NULL,
  -- 同一次执行内单调递增，就是「第几轮」。
  seq             BIGINT UNSIGNED NOT NULL,
  session_id      VARCHAR(191) NOT NULL DEFAULT '',
  machine_id      VARCHAR(191) NOT NULL DEFAULT '',
  agent           VARCHAR(191) NOT NULL DEFAULT '',
  -- 这一轮的最终文本。超长会被截断，truncated 如实标注——静默丢一半比不留还糟。
  text            MEDIUMTEXT NOT NULL,
  truncated       TINYINT(1)   NOT NULL DEFAULT 0,
  -- overflow=1 的那一行不带正文，只是一个「后面还有，没有留」的诚实标记：
  -- 一次执行的轮数有上界，到顶不静默停记。
  overflow        TINYINT(1)   NOT NULL DEFAULT 0,
  code            VARCHAR(64)  NOT NULL DEFAULT '',
  idempotency_key VARCHAR(191) NOT NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, work_order_id, attempt, seq),
  UNIQUE KEY uq_worker_turn_idem (owner, work_order_id, attempt, idempotency_key),
  KEY idx_worker_turn_project (owner, project_id),
  CONSTRAINT fk_worker_turn_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
