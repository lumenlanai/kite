-- 0040 agent 定时问候配置与幂等运行账本（v0.6.14 plan01）。
-- 配置与 machine token scope 解耦：token 轮换 / 重新入册不得丢失用户的自动化开关。
-- 全部 DEFAULT 均为常量；时间由应用层写 NOW(6)，保持阿里云 RDS GTID-safe。

CREATE TABLE IF NOT EXISTS agent_say_hi_schedule (
  account_id VARCHAR(191) NOT NULL,
  local_time CHAR(5) NOT NULL DEFAULT '',
  timezone VARCHAR(64) NOT NULL DEFAULT '',
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS agent_say_hi_policy (
  account_id VARCHAR(191) NOT NULL,
  machine_id VARCHAR(191) NOT NULL,
  agent VARCHAR(64) NOT NULL,
  enabled TINYINT(1) NOT NULL DEFAULT 0,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (account_id, machine_id, agent),
  KEY idx_say_hi_policy_machine (machine_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS agent_say_hi_run (
  account_id VARCHAR(191) NOT NULL,
  vendor VARCHAR(64) NOT NULL,
  subscription_key VARCHAR(191) NOT NULL,
  schedule_date DATE NOT NULL,
  request_id VARCHAR(191) NOT NULL,
  machine_id VARCHAR(191) NOT NULL,
  agent VARCHAR(64) NOT NULL,
  status VARCHAR(32) NOT NULL,
  lease_until DATETIME(6) NULL,
  accepted_at DATETIME(6) NULL,
  completed_at DATETIME(6) NULL,
  error_code VARCHAR(64) NOT NULL DEFAULT '',
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (account_id, vendor, subscription_key, schedule_date),
  UNIQUE KEY uq_say_hi_run_request (request_id),
  KEY idx_say_hi_run_lease (status, lease_until)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
