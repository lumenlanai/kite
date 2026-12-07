-- 把 #770 的鹿灯专用“默认派给谁”升级为 Kite 通用默认领队配置。
--
-- 迁移只新增表并复制已有机器 / Agent，不删除旧表。新 relay 写 profile 时继续镜像这两个核心字段到旧表，
-- 使回滚到 #770 版本时仍能看到用户最后一次选择。CREATE + INSERT 均幂等：若进程在写迁移账本前退出，
-- 重跑不会清掉新表里已存在的 workspace / methodology / limits。

CREATE TABLE IF NOT EXISTS orchestrator_profiles (
  account_id                    VARCHAR(64)   NOT NULL,
  machine_id                    VARCHAR(256)  NOT NULL DEFAULT '',
  agent                         VARCHAR(128)  NOT NULL DEFAULT '',
  workspace                     VARCHAR(4096) NOT NULL DEFAULT '',
  methodology_provider          VARCHAR(64)   NOT NULL DEFAULT '',
  methodology_id                VARCHAR(128)  NOT NULL DEFAULT '',
  methodology_version           VARCHAR(64)   NOT NULL DEFAULT '',
  methodology_sha256            CHAR(64)      NOT NULL DEFAULT '',
  max_parallel_workers          TINYINT UNSIGNED NOT NULL DEFAULT 4,
  max_attempts_per_work_order   TINYINT UNSIGNED NOT NULL DEFAULT 2,
  max_delegation_depth          TINYINT UNSIGNED NOT NULL DEFAULT 1,
  dispatch_policy_json          JSON NOT NULL,
  revision                      BIGINT UNSIGNED NOT NULL DEFAULT 1,
  updated_at                    DATETIME(6) NOT NULL,
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

INSERT INTO orchestrator_profiles (
  account_id, machine_id, agent, workspace,
  methodology_provider, methodology_id, methodology_version, methodology_sha256,
  max_parallel_workers, max_attempts_per_work_order, max_delegation_depth,
  dispatch_policy_json, revision, updated_at
)
SELECT
  account_id, default_machine_id, default_agent, '',
  '', '', '', '',
  4, 2, 1,
  JSON_OBJECT(
    'defaultEffect', 'deny',
    'machineRules', JSON_ARRAY(),
    'agentRules', JSON_ARRAY(),
    'providerRules', JSON_ARRAY(),
    'routingRules', JSON_ARRAY()
  ),
  1, updated_at
FROM deerlight_delegation_defaults
ON DUPLICATE KEY UPDATE
  machine_id = VALUES(machine_id),
  agent = VALUES(agent),
  updated_at = GREATEST(orchestrator_profiles.updated_at, VALUES(updated_at));
