-- 升级前所有暂存消息均为字面文本；旧实例省略此列的新写入也保持原语义。
ALTER TABLE session_staged_items ADD COLUMN expand_mentions TINYINT(1) NOT NULL DEFAULT 0;
