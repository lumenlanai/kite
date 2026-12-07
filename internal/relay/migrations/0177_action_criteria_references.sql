-- Destination metadata for action-owned criteria; startup inspects the column
-- before this DDL so rerunning an earlier C11 candidate is safe.
ALTER TABLE agent_task_criteria ADD COLUMN handoff_json JSON NULL;
-- Startup backfill query: the Go migration pages by primary key and persists
-- only references (never criteria state). ? is the preceding task id.
SELECT id,governance_json FROM agent_tasks
WHERE id>? AND governance_json IS NOT NULL
AND JSON_CONTAINS_PATH(governance_json,'one','$.criterionRefs')=0
ORDER BY id LIMIT 200;
