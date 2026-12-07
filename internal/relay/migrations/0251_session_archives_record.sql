-- v0.27.1 回看 C2：一份已结束对话的结构化记录（kite.conv-record v1）挂在它最新的归档行上。
-- 记录对象本身在 sessions/ 前缀下（.conv.json.gz），这里只存索引与状态：
--   record_state   ready / pending / failed / superseded / none
--   record_source  native / legacy / legacy_text
--   record_digest  gzip 前 JSON 的 sha256，也是历史视图的纪元（rec:<digest>）
-- 只加列、只加索引；旧行 record_state 为 NULL 表示「还没整理」，由补算任务捡起。
ALTER TABLE session_archives
  ADD COLUMN record_state VARCHAR(16) NULL,
  ADD COLUMN record_source VARCHAR(16) NULL,
  ADD COLUMN record_version SMALLINT NULL,
  ADD COLUMN record_items INT NULL,
  ADD COLUMN record_digest CHAR(64) NULL,
  ADD COLUMN record_failure VARCHAR(48) NULL,
  ADD COLUMN record_at DATETIME(6) NULL;

CREATE INDEX idx_session_archives_record ON session_archives (account_id, record_state, archived_at);
