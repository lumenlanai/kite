-- 0012 会话归档索引表（[plan 17 WS-2]）
-- daemon 上报会话 jsonl → relay 脱敏校验 + 转 md → 落 OSS 用户目录（jsonl/md/meta 三对象）后，
-- 在此登记一行索引：owner（多租守门）+ 机器/会话归属 + 三对象 Key + 状态/脱敏标记/体积。
-- web「归档会话」列表/回放/删除据此查；删除把 status 置 deleted（软删，OSS 对象级联删除在 repo 侧做）。

CREATE TABLE IF NOT EXISTS session_archives (
  id             VARCHAR(191) PRIMARY KEY,
  session_id     VARCHAR(191) NOT NULL,
  account_id     VARCHAR(191) NOT NULL DEFAULT '',
  machine_id     VARCHAR(191) NOT NULL DEFAULT '',
  title          VARCHAR(512) NOT NULL DEFAULT '',
  vendor         VARCHAR(64)  NOT NULL DEFAULT '',
  workspace      TEXT,
  key_jsonl      VARCHAR(512) NOT NULL DEFAULT '',
  key_md         VARCHAR(512) NOT NULL DEFAULT '',
  key_meta       VARCHAR(512) NOT NULL DEFAULT '',
  status         VARCHAR(32)  NOT NULL DEFAULT 'archived',
  redacted       TINYINT(1)   NOT NULL DEFAULT 1,
  raw_size       BIGINT       NOT NULL DEFAULT 0,
  archived_at    DATETIME(6)  NOT NULL,
  deleted_at     DATETIME(6)  NULL
);

CREATE INDEX idx_archives_account ON session_archives (account_id, archived_at);

CREATE INDEX idx_archives_session ON session_archives (session_id);

CREATE INDEX idx_archives_machine ON session_archives (machine_id, archived_at);
