-- Cover the pending/expired-processing key-only claim branches in receive order.
-- INPLACE/LOCK=NONE permits concurrent DML; short metadata locks are still
-- required at start/end. Startup applies the existing bounded MDL retry policy.
CREATE INDEX idx_terminal_inbox_claim_order ON terminal_event_inbox
 (status, received_at, delivery_id, available_at, lease_until, session_id, session_seq)
 ALGORITHM=INPLACE LOCK=NONE;
