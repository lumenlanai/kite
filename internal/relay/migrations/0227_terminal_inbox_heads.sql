-- Loose MIN(session_seq) per active status + machine + session. Applied/dead
-- history is outside the status ranges; queued tails are skipped by the index.
-- Retain 0226 so rollback to the previous application remains compatible.
CREATE INDEX idx_terminal_inbox_heads ON terminal_event_inbox
 (status, machine_id, session_id, session_seq)
 ALGORITHM=INPLACE LOCK=NONE;
