-- 0033 跨机委派「四粒度授权」持久化（v0.5.0 plan 04·授权中心）：
-- ②command_rule（该路由上这条命令原文精确放行）+ ③delegation（一台机器整台开放给某一台控制机，带 expiry）
-- 跨 relay 重启留存。④fleet_unlock（全机群解锁）+ ①pending 待授权 + 「允许这次」一次性 grant 纯内存
-- （重启丢＝重解锁 / 重撞门，可接受），不建表。
-- command 原文可长（remote_agent 是 prompt 原文），用 TEXT 存；唯一约束落 command_sha256（十六进制，定长可入索引）。
-- GTID-safe：常量 DEFAULT + NOW(6) 函数默认（RDS 允许）。逐句以 ';' 分隔（migrate 按 ';' 切分执行）。

CREATE TABLE IF NOT EXISTS command_rule (
  id             VARCHAR(64)  NOT NULL,
  owner          VARCHAR(191) NOT NULL,
  origin_machine VARCHAR(191) NOT NULL,
  target_machine VARCHAR(191) NOT NULL,
  action         VARCHAR(32)  NOT NULL,
  command        TEXT         NOT NULL,
  command_sha256 CHAR(64)     NOT NULL,
  created_at     DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (id),
  UNIQUE KEY uq_rule (owner, origin_machine, target_machine, action, command_sha256),
  KEY idx_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS delegation (
  owner              VARCHAR(191) NOT NULL,
  controller_machine VARCHAR(191) NOT NULL,
  target_machine     VARCHAR(191) NOT NULL,
  expiry             DATETIME(6)  NULL,
  created_at         DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (owner, controller_machine, target_machine),
  KEY idx_deleg_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
