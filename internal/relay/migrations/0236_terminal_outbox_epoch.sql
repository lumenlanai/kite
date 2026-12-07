-- Named-column v0.26.10 inserts keep the empty-epoch default (D10/D26).
ALTER TABLE terminal_event_inbox ADD COLUMN outbox_epoch VARCHAR(32) NOT NULL DEFAULT '', ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE terminal_event_tombstones ADD COLUMN outbox_epoch VARCHAR(32) NOT NULL DEFAULT '', ALGORITHM=INPLACE, LOCK=NONE;
