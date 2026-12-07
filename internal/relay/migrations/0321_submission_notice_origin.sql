-- Ordinary todos can cite a submission too. Keep the notice writer's link
-- independent of the editable body, state and refs.
ALTER TABLE agent_task_todos ADD COLUMN submission_id VARCHAR(64) NOT NULL DEFAULT '';

-- A retained notice receipt also identifies a todo edited after its creation.
UPDATE agent_task_write_keys k
JOIN agent_task_todos t ON t.id=CAST(JSON_UNQUOTE(JSON_EXTRACT(k.result_json,'$.id')) AS UNSIGNED)
  AND t.task_id=BINARY k.task_id AND t.owner=BINARY k.owner
SET t.submission_id=SUBSTRING(JSON_UNQUOTE(JSON_EXTRACT(k.result_json,'$.refs[0]')),12)
WHERE k.op='submission_todo' AND t.submission_id='';

-- After receipt expiry the original notice has a relay revision and a single
-- submission reference. Both refs columns are TEXT on older deployments.
UPDATE agent_task_todos t
JOIN agent_task_work_records r ON r.task_id=BINARY t.task_id AND r.owner=BINARY t.owner
  AND r.kind='submission' AND JSON_EXTRACT(t.refs_json,'$')=JSON_ARRAY(CONCAT('submission:',r.id))
JOIN agent_task_log l ON l.owner=t.owner AND l.task_id=t.task_id AND l.kind='dossier_revision'
  AND l.writer='relay' AND JSON_EXTRACT(l.refs_json,'$')=JSON_ARRAY(CONCAT('dossier-revision:',t.rev))
SET t.submission_id=r.id
WHERE t.submission_id='' AND t.who='host' AND t.kind='do';
