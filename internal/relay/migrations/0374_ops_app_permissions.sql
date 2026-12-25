-- Using the operations app now takes the two operations permissions. A member
-- who already had the bundled app switched on keeps what they could do: both
-- are recorded as allowed, marked as coming from this upgrade. A choice already
-- stored is left as it is.
INSERT INTO addon_app_state (owner, install_id, view, body, bytes, updated_at_ms)
SELECT i.scope_id, i.id, '~grants', g.body, LENGTH(g.body), g.at_ms
FROM addon_installs i
CROSS JOIN (
  SELECT at_ms, JSON_OBJECT(
    'ops_view', JSON_OBJECT('state', 'allowed', 'at', at_ms, 'from', 'upgrade'),
    'ops_act', JSON_OBJECT('state', 'allowed', 'at', at_ms, 'from', 'upgrade')) AS body
  FROM (SELECT CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS UNSIGNED) AS at_ms) t
) g
WHERE i.name = 'ops' AND i.source = 'builtin' AND i.scope = 'user' AND i.state = 'active'
  AND NOT EXISTS (SELECT 1 FROM addon_app_state s
    WHERE s.owner = i.scope_id AND s.install_id = i.id AND s.view = '~grants');
