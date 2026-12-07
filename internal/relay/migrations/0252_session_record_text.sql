-- v0.27.1 回看 C5：会话记录的检索正文（只有脱敏后的用户 / 智能体 / 提问正文字段，不含思考、工具输出、命令原文）。
-- 按 16 KB 切块（每份记录最多 256 KB），FULLTEXT 用 ngram 解析器（中文按二字切词）。
-- 「一份记录」= 一个 archive_id 的全部块；记录被取代或删除时同事务删掉旧块。
CREATE TABLE IF NOT EXISTS session_record_text (
  owner       VARCHAR(191) NOT NULL,
  archive_id  VARCHAR(191) NOT NULL,
  session_id  VARCHAR(191) NOT NULL DEFAULT '',
  task_id     VARCHAR(64)  NOT NULL DEFAULT '',
  chunk_no    SMALLINT     NOT NULL,
  body        MEDIUMTEXT   NOT NULL,
  PRIMARY KEY (archive_id, chunk_no),
  KEY idx_session_record_text_owner_task (owner, task_id),
  KEY idx_session_record_text_owner_session (owner, session_id),
  FULLTEXT KEY ft_session_record_text_body (body) WITH PARSER ngram
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
