-- STORE-FILES: byte state lives with each source row, tickets only freeze intent.
ALTER TABLE agent_task_docs ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'active';
ALTER TABLE agent_task_docs ADD COLUMN trashed_at DATETIME(6) NULL;
ALTER TABLE agent_task_docs ADD COLUMN purge_after DATETIME(6) NULL;
ALTER TABLE agent_task_docs ADD COLUMN trash_ticket VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE action_images ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'active';
ALTER TABLE action_images ADD COLUMN trashed_at DATETIME(6) NULL;
ALTER TABLE action_images ADD COLUMN purge_after DATETIME(6) NULL;
ALTER TABLE action_images ADD COLUMN trash_ticket VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE session_archives ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT 'active';
ALTER TABLE session_archives ADD COLUMN trashed_at DATETIME(6) NULL;
ALTER TABLE session_archives ADD COLUMN purge_after DATETIME(6) NULL;
ALTER TABLE session_archives ADD COLUMN trash_ticket VARCHAR(64) NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS storage_custom_nodes (
 id VARCHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 parent_id VARCHAR(64) NOT NULL DEFAULT '', kind VARCHAR(8) NOT NULL,
 name VARCHAR(255) NOT NULL, name_key VARCHAR(255) NOT NULL, active_name VARCHAR(255) NULL,
 object_key VARCHAR(1024) NOT NULL DEFAULT '', size_bytes BIGINT NOT NULL DEFAULT 0,
 sha256 CHAR(64) NOT NULL DEFAULT '', mime VARCHAR(191) NOT NULL DEFAULT 'application/octet-stream',
 upload_state VARCHAR(16) NOT NULL DEFAULT 'committed', reservation_id VARCHAR(64) NOT NULL DEFAULT '',
 writable_until DATETIME(6) NULL, version BIGINT NOT NULL DEFAULT 1,
 state VARCHAR(16) NOT NULL DEFAULT 'active', trashed_at DATETIME(6) NULL,
 purge_after DATETIME(6) NULL, trash_ticket VARCHAR(64) NOT NULL DEFAULT '',
 created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL,
 UNIQUE KEY storage_custom_name(owner,parent_id,active_name),
 KEY storage_custom_parent(owner,parent_id,state), KEY storage_custom_expiry(state,purge_after),
 KEY storage_custom_upload(upload_state,writable_until)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_cleanup_tickets (
 id VARCHAR(64) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 actor_kind VARCHAR(24) NOT NULL, actor_id VARCHAR(191) NOT NULL,
 mode VARCHAR(8) NOT NULL, selections JSON NOT NULL, items JSON NOT NULL,
 items_hash CHAR(64) NOT NULL, refs JSON NOT NULL, external_refs_unknown BOOLEAN NOT NULL DEFAULT FALSE,
 state VARCHAR(24) NOT NULL DEFAULT 'awaiting_user', decision_id VARCHAR(64) NOT NULL,
 confirm_key VARCHAR(160) NOT NULL DEFAULT '', confirmed_by VARCHAR(191) NOT NULL DEFAULT '',
 job JSON NULL, expires_at DATETIME(6) NOT NULL, created_at DATETIME(6) NOT NULL,
 confirmed_at DATETIME(6) NULL, updated_at DATETIME(6) NOT NULL,
 KEY storage_cleanup_owner(owner,state,created_at), KEY storage_cleanup_due(state,updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_file_keys (
 owner VARCHAR(191) NOT NULL, idem_key VARCHAR(160) NOT NULL, op VARCHAR(32) NOT NULL,
 args_sha CHAR(64) NOT NULL, result JSON NOT NULL, created_at DATETIME(6) NOT NULL,
 PRIMARY KEY(owner,op,idem_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS action_file_refs (
 owner VARCHAR(191) NOT NULL, task_id VARCHAR(64) NOT NULL, target_path VARCHAR(255) NOT NULL,
 target_version INT NOT NULL DEFAULT 0, source_kind VARCHAR(32) NOT NULL, source_id VARCHAR(191) NOT NULL,
 created_at DATETIME(6) NOT NULL,
 PRIMARY KEY(owner,task_id,target_path,target_version,source_kind,source_id),
 KEY action_file_ref_source(owner,task_id,source_kind,source_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS storage_file_audit (
 id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, owner VARCHAR(191) NOT NULL,
 actor VARCHAR(191) NOT NULL, operation VARCHAR(32) NOT NULL, target VARCHAR(1024) NOT NULL,
 result VARCHAR(64) NOT NULL, created_at DATETIME(6) NOT NULL,
 KEY storage_file_audit_owner(owner,id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE INDEX storage_doc_trash ON agent_task_docs(owner,state,purge_after);
CREATE INDEX storage_archive_trash ON session_archives(account_id,state,purge_after);
ALTER TABLE storage_purge_jobs ADD COLUMN ticket_id VARCHAR(64) NOT NULL DEFAULT '';
-- An in-flight artifact can finish after its project was hidden. Keep its scope
-- for a new explicit preview; it is never implicitly added to an approved set.
CREATE TABLE IF NOT EXISTS storage_project_object_refs (
 owner VARCHAR(191) NOT NULL, project_id VARCHAR(64) NOT NULL, object_hash CHAR(64) NOT NULL,
 object_key VARCHAR(1024) NOT NULL,
 PRIMARY KEY(owner,project_id,object_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE storage_purge_objects ADD COLUMN expected_bytes BIGINT NULL;
ALTER TABLE storage_purge_objects ADD COLUMN expected_etag VARCHAR(256) NULL;

CREATE TABLE IF NOT EXISTS storage_quota_alerts (
 owner VARCHAR(191) NOT NULL PRIMARY KEY, over_quota BOOLEAN NOT NULL DEFAULT FALSE,
 period BIGINT NOT NULL DEFAULT 0, notified_period BIGINT NOT NULL DEFAULT 0,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Freeze legacy project work until its owner confirms a fresh permanent ticket.
-- Existing claims remain as project-scope metadata for late objects.
UPDATE storage_purge_objects o JOIN storage_purge_jobs j ON j.owner=o.owner AND j.project_id=o.project_id
 SET o.state='awaiting_user',o.next_at='9999-01-01'
 WHERE j.ticket_id='' AND j.phase<>'done' AND o.state<>'done';
UPDATE storage_purge_jobs SET phase='awaiting_user',next_at='9999-01-01'
 WHERE ticket_id='' AND phase<>'done';
