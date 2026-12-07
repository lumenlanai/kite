-- v0.16.5：通知迁移增量 import。
--
-- import 成功处理一条通知后，把源行指纹（sha256，只存哈希不存内容）写进 imported_digest；
-- 下一次 import 指纹没变的条目直接跳过，不再逐条请求平台。没有指纹的条目（旧版本导入的、
-- 导入之后才转发的）照常处理。
-- 纯加法：可空、无默认值；v0.16.4 写这张表都带列名，不读这一列，可与本迁移并存。
ALTER TABLE notify_import_payloads ADD COLUMN imported_digest CHAR(64) NULL;
