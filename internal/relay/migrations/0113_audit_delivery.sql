-- Forward from the unchanged authoritative chain. Startup does not replay already accepted legacy rows.
CREATE TABLE IF NOT EXISTS audit_forward_progress (
 id TINYINT NOT NULL PRIMARY KEY,
 last_seq BIGINT NOT NULL,
 started_at DATETIME(6) NOT NULL
) ENGINE=InnoDB;
INSERT INTO audit_forward_progress (id,last_seq,started_at)
 SELECT 1,COALESCE(MAX(chain_seq),0),UTC_TIMESTAMP(6) FROM audit_log
 ON DUPLICATE KEY UPDATE id=id;
CREATE TABLE IF NOT EXISTS audit_forward_rejections (
 chain_seq BIGINT NOT NULL PRIMARY KEY,
 reason VARCHAR(64) NOT NULL,
 attempts INT UNSIGNED NOT NULL DEFAULT 1,
 next_at DATETIME(6) NOT NULL,
 delivered_at DATETIME(6) NULL,
 INDEX idx_audit_retry(delivered_at,next_at)
) ENGINE=InnoDB;
-- Only actions previously absent from the central registry are eligible for historical replay.
-- No original timestamp, actor, chain hash, or raw audit row is rewritten.
INSERT IGNORE INTO audit_forward_rejections (chain_seq,reason,next_at)
 SELECT chain_seq,'legacy_unregistered',UTC_TIMESTAMP(6) FROM audit_log
 WHERE at >= UTC_TIMESTAMP(6) - INTERVAL 29 DAY AND kind IN (
 'debug.tunnel.open','debug.tunnel.close','debug.tunnel.denied','debug.tunnel.deliver','debug.tunnel.ask',
 'action.start','action.rearrange','action.cancel','action.scope.request','action.scope.approve','action.scope.deny','action.scope.execute',
 'workspace.resolve','workspace.clone','delegation.delete','delegation.clear','archive.clear',
 'memory.write','memory.forget','memory.archive.read','memory.archive.digested',
 'app-connect.authorize','app-connect.establish','app-connect.rotate','app-connect.revoke','call.headless','call.delegate');
