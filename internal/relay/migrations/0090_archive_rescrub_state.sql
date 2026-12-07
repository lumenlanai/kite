-- v0.10.9 plan 04：存量归档回洗的**迁移进度**。
--
-- 缘由：回洗是一次跨全部账户的生产数据迁移（用户 2026-08-25 的判断），
-- 而它第一版被做成了「手动调端点 + 游标存在运维的 shell 变量里」——
-- 那不具备迁移该有的三样：进度不持久（中断即丢，只能从头白跑一遍几千次对象读取）、
-- 没有执行记录（跑没跑过、跑到哪只在日志里）、靠人记得去调。
--
-- 一行一个 vendor（目前只有 codex 有已知的注入形态）。
--   · cursor_at    —— 已推进到的归档时间（游标）。NULL = 还没开始。
--   · finished_at  —— 非空即「这一遍已经翻到底」。
--   · heartbeat_at —— 单飞锁：正在跑的那个副本定期续，陈旧即可被接管
--     （relay 可能多副本；锁必须能自己过期，否则一次崩溃就把回洗永久锁死）。
CREATE TABLE IF NOT EXISTS archive_rescrub_state (
  vendor        VARCHAR(64)     NOT NULL,
  cursor_at     DATETIME(6)     NULL,
  scanned       BIGINT UNSIGNED NOT NULL DEFAULT 0,
  changed       BIGINT UNSIGNED NOT NULL DEFAULT 0,
  written       BIGINT UNSIGNED NOT NULL DEFAULT 0,
  lines_removed BIGINT UNSIGNED NOT NULL DEFAULT 0,
  titles_fixed  BIGINT UNSIGNED NOT NULL DEFAULT 0,
  failed        BIGINT UNSIGNED NOT NULL DEFAULT 0,
  started_at    DATETIME(6)     NULL,
  finished_at   DATETIME(6)     NULL,
  heartbeat_at  DATETIME(6)     NULL,
  updated_at    DATETIME(6)     NOT NULL,
  PRIMARY KEY (vendor)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
