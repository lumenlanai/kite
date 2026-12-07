-- DSH relay 共用部分：送达行记下「已发给智能体」的时刻（只有 DSH 的行才有值），
-- 会话记录记下还没确认的续接请求（编号 + 发出时刻），relay 重启后仍能认出自己发出的那一次续接。
-- 会话记录另存承载（只为 DSH 写入），ACP 的 DSH 在 relay 重启后仍认得出来。
-- 两处都是可空或带默认值的新列：旧版本 relay 不读不写，回退安全。
ALTER TABLE session_deliveries ADD COLUMN written_at DATETIME(6) NULL;
ALTER TABLE sessions ADD COLUMN transport VARCHAR(16) NOT NULL DEFAULT '', ADD COLUMN pending_resume_request_id VARCHAR(160) NOT NULL DEFAULT '', ADD COLUMN pending_resume_at DATETIME(6) NULL;
