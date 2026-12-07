-- Preserve all existing claim/retention/heads indexes, including FORCE INDEX names.
ALTER TABLE terminal_event_inbox DROP INDEX uniq_terminal_inbox_session_seq,
 ADD UNIQUE INDEX uniq_terminal_inbox_session_seq (machine_id,session_id,outbox_epoch,session_seq), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE terminal_event_tombstones DROP INDEX uniq_terminal_tombstone_session_seq,
 ADD UNIQUE INDEX uniq_terminal_tombstone_session_seq (machine_id,session_id,outbox_epoch,session_seq), ALGORITHM=INPLACE, LOCK=NONE;
