-- Preserve cleanup ticket deduplication without a temporary table; the due
-- indexes let empty rounds return before the ordered owner/ticket scan.
CREATE INDEX p0w_docs_ticket ON agent_task_docs (owner,trash_ticket,state,purge_after);
CREATE INDEX p0w_archives_ticket ON session_archives (account_id,trash_ticket,state,purge_after);
CREATE INDEX p0w_custom_ticket ON storage_custom_nodes (owner,trash_ticket,state,purge_after);
CREATE INDEX p0w_docs_due ON agent_task_docs (state,purge_after);
CREATE INDEX p0w_archives_due ON session_archives (state,purge_after);
