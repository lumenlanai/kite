-- Business receipt + stable pending audit intent. Audit writers never run inside its transaction.
CREATE TABLE IF NOT EXISTS restart_receipts (
 receipt_key CHAR(64) NOT NULL,
 machine_id VARCHAR(191) NOT NULL,
 request_id CHAR(64) NOT NULL,
 started_at VARCHAR(64) NOT NULL,
 phase VARCHAR(16) NOT NULL,
 payload JSON NOT NULL,
 actor VARCHAR(191) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 audit_payload JSON NULL,
 PRIMARY KEY(receipt_key),
 UNIQUE KEY uq_restart_receipt_phase(machine_id,request_id,started_at,phase),
 KEY idx_restart_receipt_machine_time(machine_id,created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Like migration 0044: only stable restart-phase targets participate in dedupe.
ALTER TABLE audit_log ADD COLUMN restart_receipt_dedupe_key VARCHAR(191)
 GENERATED ALWAYS AS (CASE WHEN kind='daemon.restart' AND target LIKE 'kite:restart:%' THEN target ELSE NULL END) VIRTUAL,
 ALGORITHM=INSTANT;
ALTER TABLE audit_log ADD UNIQUE KEY uq_audit_restart_receipt(restart_receipt_dedupe_key), ALGORITHM=INPLACE, LOCK=NONE;
