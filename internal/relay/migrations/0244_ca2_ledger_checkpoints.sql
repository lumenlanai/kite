-- Existing writers omit these nullable columns; their historical facts stay intact.
-- One immutable additive checkpoint may be retried after a lost commit acknowledgement.
ALTER TABLE traffic_entries ADD COLUMN checkpoint_key VARCHAR(64) NULL;
ALTER TABLE traffic_entries ADD UNIQUE KEY idx_traffic_entries_checkpoint (checkpoint_key);
ALTER TABLE device_traffic ADD COLUMN ca2_checkpoint VARCHAR(64) NULL;
