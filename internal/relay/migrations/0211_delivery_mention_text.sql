-- 对话里 @ 提到电脑：用户输入的原文（含 {{kite:machine:…}} 占位）。送达记录的 text 是展开后的形态且终态即清，
-- 这一列不随终态清除，对话回显配上这条送达时附给气泡画「@名字」高亮；会话删除、注销账号时随送达记录一起删，
-- 没送到的正文超期清除时一并清。只有正文含占位时才有值。
ALTER TABLE session_deliveries ADD COLUMN mention_text MEDIUMTEXT NULL;
