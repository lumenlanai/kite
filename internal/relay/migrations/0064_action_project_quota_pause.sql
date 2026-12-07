-- 0064 领队账号额度用尽导致的自动暂停（[v0.7.16]）。纯 additive、GTID-safe。
--
-- quota_paused_at 非空 = 这次 paused 是额度导致的，只有它允许被额度协调器自动拉回 running；
-- 领队 PTY 结束等其它原因的 paused 保持 NULL，永不自动恢复。
-- quota_resume_at = 额度窗口报出的恢复时刻，既是复查的时间锚，也是「预计 HH:MM 恢复」的来源。
--
-- 存量行取 NULL：既有 paused 项目一律按「非额度暂停」处理，不会被这次上线突然拉起来。
ALTER TABLE action_projects
    ADD COLUMN quota_paused_at DATETIME(6) NULL,
    ADD COLUMN quota_resume_at DATETIME(6) NULL;
