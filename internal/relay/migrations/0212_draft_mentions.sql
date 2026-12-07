-- 对话输入框草稿里的 @ 提到电脑：按位置记的引用列表（JSON），随草稿存服务端，刷新、换设备都还在。
-- 草稿被送出（受理）、清空或写成别的内容时一并清；会话删除、注销账号时随草稿行一起删。
ALTER TABLE session_drafts ADD COLUMN mentions TEXT NULL;
