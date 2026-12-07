-- Durable admission/ACK head, one row per machine/session/outbox epoch.
CREATE TABLE IF NOT EXISTS terminal_inbox_watermarks (
 machine_id VARCHAR(191) NOT NULL,
 session_id VARCHAR(191) NOT NULL,
 outbox_epoch VARCHAR(32) NOT NULL DEFAULT '',
 w_seq BIGINT NOT NULL,
 w_delivery_id VARCHAR(191) NOT NULL,
 w_type VARCHAR(64) NOT NULL,
 w_payload_sha CHAR(64) NOT NULL,
 w_ack TINYINT NULL,
 w_ack_reason VARCHAR(255) NULL,
 session_done TINYINT NOT NULL DEFAULT 0,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (machine_id,session_id,outbox_epoch),
 KEY idx_tiw_machine_updated (machine_id,updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
