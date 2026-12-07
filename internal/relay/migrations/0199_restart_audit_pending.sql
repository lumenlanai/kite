-- I20: independent indexed audit debt; no business-history time window here.
ALTER TABLE restart_receipts ADD COLUMN audit_pending TINYINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT;
UPDATE restart_receipts SET audit_pending=(audit_payload IS NOT NULL);
ALTER TABLE restart_receipts ADD KEY idx_restart_audit_pending(audit_pending,created_at,receipt_key), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE restart_receipts ADD KEY idx_restart_machine_audit_pending(machine_id,audit_pending,created_at,receipt_key), ALGORITHM=INPLACE, LOCK=NONE;
