UPDATE sessions SET transport='acp'
WHERE transport='' AND tui=0 AND ended_at IS NULL AND archived_at IS NULL
  AND (server_id IS NULL OR server_id='') AND action_role='' AND phase<>'preparing'
  AND kind NOT IN ('shell','ssh')
  AND vendor NOT IN ('deepseek-harness','deepseek','dsh') AND agent NOT IN ('deepseek-harness','deepseek','dsh');
