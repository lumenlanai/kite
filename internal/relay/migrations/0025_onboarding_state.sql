-- 0025 首登激活引导状态表（plan04 WS1 首登 onboarding / Product Tour）。
-- per-account 一行：跨设备一致的「上手进度」（completed/dismissed/tourSeen + checklist），
-- 服务端权威（web localStorage 仅 first-paint 加速）。relay 只承「不透明存储」——checklist 的
-- 完成判据语义全在 web（fleet/session 快照喂判据），relay 原样存取该 JSON 对象、不解析其内部键。
--
-- GTID-safe（阿里云 RDS 强一致，见 0008 Error 3775 教训 / 0016 范式）：
--   · 全部常量 DEFAULT（禁表达式 DEFAULT，如 DEFAULT('{}')）；checklist JSON 应用层写值（建表无 JSON 默认）；
--   · 时间默认用 NOW(6) 函数默认（RDS 允许，0015/0016 实证）；
--   · updated_at 无 ON UPDATE → 应用层写（handler/repo 自管）；
--   · CREATE TABLE IF NOT EXISTS 幂等 + utf8mb4。
-- 改本表加列须同步 onboarding_repo_mysql.go 的 INSERT/VALUES/args 与 SELECT/Scan（0015 教训）。

CREATE TABLE IF NOT EXISTS onboarding_state (
  account_id  VARCHAR(191) PRIMARY KEY,
  completed   TINYINT(1)   NOT NULL DEFAULT 0,   -- 引导整体已完成（不再首登拉起空状态）
  dismissed   TINYINT(1)   NOT NULL DEFAULT 0,   -- 用户主动关掉 checklist 浮层（仍可从「?」重开）
  tour_seen   TINYINT(1)   NOT NULL DEFAULT 0,   -- driver.js 微 tour 已触发过一次（首会话后只弹一次）
  checklist   JSON         NULL,                 -- 不透明对象：web 拥有键语义，relay 原样存取（应用层写值）
  created_at  DATETIME(6)  NOT NULL DEFAULT NOW(6),
  updated_at  DATETIME(6)  NOT NULL DEFAULT NOW(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
