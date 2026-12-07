-- 草稿里的话若是从某条没送到的记录放回来的，记下那条记录的送达编号：刷新、换设备后再发，仍能让旧记录让位。
ALTER TABLE session_drafts ADD COLUMN restored_from VARCHAR(160) NOT NULL DEFAULT '';
