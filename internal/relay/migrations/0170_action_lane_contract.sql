-- AN: nullable additive roster metadata; old action declarations remain intact.
ALTER TABLE agent_task_lanes ADD COLUMN contract_json JSON NULL;
ALTER TABLE agent_tasks ADD COLUMN governance_json JSON NULL;
UPDATE agent_task_lanes
SET contract_json=JSON_OBJECT('planned', JSON_OBJECT('agent', agent, 'model', model, 'effort', effort))
WHERE contract_json IS NULL AND (agent<>'' OR model<>'' OR effort<>'');
