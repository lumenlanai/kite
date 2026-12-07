-- 回显不再从正文剥题面；旧记录为 NULL，不把题面冒充答案。旧 relay 不读此列，回退安全。
ALTER TABLE session_deliveries ADD COLUMN answer_shown MEDIUMTEXT NULL;
