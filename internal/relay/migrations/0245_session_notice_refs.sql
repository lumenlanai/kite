-- 通知背后的编号：通知正文不再夹带编号，relay 在通知发出之前把编号记在这里，
-- 以对话条目上能看到的送达编号为键；对话页按它画小标签，智能体经 get_notice_refs 取。
CREATE TABLE IF NOT EXISTS session_notice_refs (
  owner        VARCHAR(191)  NOT NULL,
  session_id   VARCHAR(191)  NOT NULL,
  notice_key   CHAR(64)      NOT NULL,
  notice_id    VARCHAR(1024) NOT NULL,
  delivery_id  VARCHAR(255)  NOT NULL DEFAULT '',
  source       VARCHAR(32)   NOT NULL,
  summary      VARCHAR(512)  NOT NULL,
  refs_json    JSON          NOT NULL,
  created_at   DATETIME(3)   NOT NULL,
  PRIMARY KEY (session_id, notice_key),
  KEY idx_notice_refs_recent (owner, session_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
