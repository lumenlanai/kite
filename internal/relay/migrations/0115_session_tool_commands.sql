-- Claim before dispatch: a crash leaves an unknown receipt, never an automatic replay.
-- No prompt, token, answer or other message content is retained here.
CREATE TABLE IF NOT EXISTS session_tool_commands (
 command_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 fingerprint CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 result JSON NOT NULL,
 error_code VARCHAR(191) NOT NULL DEFAULT '',
 created_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
