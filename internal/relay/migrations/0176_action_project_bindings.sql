-- Local bindings could carry ecosystem links without a Robin project. Preserve
-- them as ordinary dossier references before removing the singleton fields.
INSERT IGNORE INTO agent_task_refs(task_id,owner,kind,ref,label,pin,created_at)
SELECT id,owner,'deerlight_project',JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.deerlightProjectId')),'','',updated_at
FROM agent_tasks WHERE JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.mode'))='local'
AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.deerlightProjectId')),'')<>'';
INSERT IGNORE INTO agent_task_refs(task_id,owner,kind,ref,label,pin,created_at)
SELECT id,owner,'flicker_project',JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.flickerProject')),'','',updated_at
FROM agent_tasks WHERE JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.mode'))='local'
AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.flickerProject')),'')<>'';
-- Convert the former singleton binding in place; preserve governance policy.
UPDATE agent_tasks
SET governance_json=JSON_SET(governance_json, '$.binding', JSON_OBJECT('projects',
 CASE WHEN JSON_UNQUOTE(JSON_EXTRACT(governance_json,'$.binding.mode'))='project'
 THEN JSON_ARRAY(JSON_REMOVE(JSON_EXTRACT(governance_json,'$.binding'),'$.mode'))
 ELSE JSON_ARRAY() END))
WHERE JSON_CONTAINS_PATH(governance_json,'one','$.binding.mode')=1;
