-- 0046 Say Hi 改用 provider 真实 resetAt（UTC），允许 Kimi 等滚动窗口一天执行多次。
-- 不设置每日 fallback：没有可信 reset_at + window_minutes 的 vendor 没有调度记录。

CREATE TABLE IF NOT EXISTS agent_say_hi_window (
  account_id VARCHAR(191) NOT NULL,
  vendor VARCHAR(64) NOT NULL,
  reset_at DATETIME(6) NOT NULL,
  window_minutes BIGINT NOT NULL,
  observed_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  PRIMARY KEY (account_id, vendor),
  KEY idx_say_hi_window_due (reset_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

ALTER TABLE agent_say_hi_run
  ADD COLUMN schedule_slot DATETIME(6) NULL AFTER schedule_date;

UPDATE agent_say_hi_run
  SET schedule_slot=CAST(CONCAT(schedule_date, ' 00:00:00') AS DATETIME(6))
  WHERE schedule_slot IS NULL;

ALTER TABLE agent_say_hi_run
  DROP PRIMARY KEY,
  MODIFY COLUMN schedule_slot DATETIME(6) NOT NULL,
  ADD PRIMARY KEY (account_id, vendor, subscription_key, schedule_slot);
