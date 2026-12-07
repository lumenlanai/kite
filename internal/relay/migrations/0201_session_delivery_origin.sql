-- N2：送达记录带上发起方（提示只给发起那次发送的页面）和随消息一起送的附件。
-- 旧行没有这两样：origin_kind 为空串按「系统」处理，附件为空。event_cursor / offered_cursor 两列不再使用，保留不删。
ALTER TABLE session_deliveries
  ADD COLUMN origin_kind VARCHAR(16) NOT NULL DEFAULT '',
  ADD COLUMN origin_page VARCHAR(160) NOT NULL DEFAULT '',
  ADD COLUMN origin_request VARCHAR(160) NOT NULL DEFAULT '',
  ADD COLUMN origin_session VARCHAR(160) NOT NULL DEFAULT '',
  ADD COLUMN attachments TEXT NULL;
