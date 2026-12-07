-- Bounded restart recovery: machine equality + kind equality + time range.
-- Migration runner inspects the exact physical shape and recovers concurrent/partial DDL.
ALTER TABLE audit_log ADD INDEX idx_audit_machine_kind_at (machine_id, kind, at), ALGORITHM=INPLACE, LOCK=NONE;
