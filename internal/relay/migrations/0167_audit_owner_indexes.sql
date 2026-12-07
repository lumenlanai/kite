-- Additive online secondary indexes; physical checks recover partially applied DDL.
ALTER TABLE audit_log ADD INDEX idx_audit_actor_at (actor, at, id), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE audit_log ADD INDEX idx_audit_machine_at (machine_id, at, id), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE delegated_task ADD INDEX idx_deltask_owner_updated (owner, updated_at, id), ALGORITHM=INPLACE, LOCK=NONE;
