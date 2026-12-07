-- 0021 系统公告（运营广播，plan 03 WS6）。lazy 物化：不预写每用户行，命中由 GET /v1/announcements 时
-- 按受众 + 时间窗 + created_at 截断合并（[plan 03 §3.5]）。配置（受众 / 正文 / 起止）全运行时数据，禁硬编码（红线）。
--
-- audience JSON（受众定向，应用层 notify.Audience 序列化）：
--   {"kind":"all"} | {"kind":"daemon_version","value":"v0.3.0"} | {"kind":"os","value":"windows"} | {"kind":"accounts","accounts":["u1","u2"]}
-- lazy 命中：now ∈ [starts_at, ends_at]（NULL 表无界）+ 受众匹配（复用 registry 机器版本 / OS）+ created_at > 账号锚点（新用户不补历史）。
--
-- GTID-safe：常量 DEFAULT；created_at 用 NOW(6)；audience/body/starts_at/ends_at 列 NULL，应用层写值（禁表达式 DEFAULT）；
--   CREATE TABLE IF NOT EXISTS 幂等 + utf8mb4。
-- 改本表加列须同步 notify_repo_mysql.go 的 INSERT/VALUES/args 与 SELECT/Scan（0015 教训）。

CREATE TABLE IF NOT EXISTS announcements (
  id          VARCHAR(191) PRIMARY KEY,
  title       VARCHAR(255) NOT NULL DEFAULT '',
  body        TEXT         NULL,
  audience    JSON         NULL,                   -- 受众规则（应用层写值）
  starts_at   DATETIME(6)  NULL,                   -- 生效起（NULL=即时）
  ends_at     DATETIME(6)  NULL,                   -- 生效止（NULL=长期）
  created_by  VARCHAR(191) NOT NULL DEFAULT '',    -- 发布 admin（actor）
  created_at  DATETIME(6)  NOT NULL DEFAULT NOW(6),
  KEY idx_window (starts_at, ends_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
