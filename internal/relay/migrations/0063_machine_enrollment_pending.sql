-- 0063 入册占位确认态：Prepare 与 owner/token 落库之间崩溃时，未确认行不得被 Hydrate 成无主机器。
-- 现有机器均为已发布记录，默认 FALSE；纯 additive、GTID-safe。
ALTER TABLE machines
    ADD COLUMN enrollment_pending TINYINT(1) NOT NULL DEFAULT 0;
