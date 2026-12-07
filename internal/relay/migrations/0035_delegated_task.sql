-- 0035 委派任务一等对象（v0.5.0 plan 09·统一底座）：把跨机委派显式化成一等对象，三入口
-- （本机 agent / 控制台 / 生态应用）共用状态机 + 观测 + 归档。本迁移落 A1 记录旁路所需最小表。
-- summary 是命令/prompt 摘要（截断存，不落全文）；result/error 亦截断。req_id 关联跨机 reqId 供回投更新终态。
-- GTID-safe：常量 DEFAULT + NOW(6)。逐句以 ';' 分隔。

CREATE TABLE IF NOT EXISTS delegated_task (
  id             VARCHAR(64)  NOT NULL,
  owner          VARCHAR(191) NOT NULL,
  origin_kind    VARCHAR(16)  NOT NULL,          -- agent / console / app
  origin_id      VARCHAR(191) NOT NULL DEFAULT '', -- agent: 发起机 machineId；console: actor
  target_machine VARCHAR(191) NOT NULL,
  target_agent   VARCHAR(64)  NOT NULL DEFAULT '',
  action         VARCHAR(32)  NOT NULL,          -- remote_exec / remote_agent
  mode           VARCHAR(16)  NOT NULL DEFAULT 'quick', -- quick / attended
  summary        VARCHAR(512) NOT NULL DEFAULT '',
  status         VARCHAR(32)  NOT NULL,          -- pending_authorization / running / done / failed / cancelled
  result         TEXT         NULL,
  error          VARCHAR(512) NOT NULL DEFAULT '',
  req_id         VARCHAR(64)  NOT NULL DEFAULT '',
  created_at     DATETIME(6)  NOT NULL DEFAULT NOW(6),
  updated_at     DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (id),
  KEY idx_deltask_owner (owner, created_at),
  KEY idx_deltask_reqid (req_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
