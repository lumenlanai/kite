-- 0007 审计 / 事件保留期裁剪（[plan 09 WS-3 / R9-a]）。
-- 共享 RDS（lumenlan_kite_dev/prod）长跑持续膨胀，须按保留期裁剪 audit_log / session_events。
-- 不依赖 RDS EVENT 调度（共享 RDS 可能禁 event_scheduler），裁剪改在 relay 进程内起定期
-- goroutine 跑（main.go 装配，分批 DELETE + LIMIT 防长事务锁，见 audit_mysql.go / session_repo_mysql.go 的 Prune）。
--
-- 本迁移只补两条索引，让进程内裁剪的 `WHERE at < ?` / `WHERE ended_at < ?` 扫描走索引、避免全表扫描：
--   - audit_log(at)：0002 已建 idx_audit_at（at DESC），裁剪 DELETE ... WHERE at < ? 可复用，无需新建。
--   - session_events(at)：0001 只对 (session_id, seq) 建主键 + (session_id, seq) 索引，无 at 索引；
--     裁剪按 at 过期 + 已 Done 会话，需要 at 索引才不全表扫。
--   - sessions(running, ended_at)：裁剪只删「已结束（running=0）且 ended_at 超期」会话的事件，
--     先用此复合索引高效圈出过期已结束会话。
-- MySQL 方言（无 Postgres `CREATE INDEX IF NOT EXISTS` / `ON CONFLICT`）：迁移幂等由 schema_migrations
-- 跟踪（migrate() 跑过即记版本不重复），故此处直接 CREATE INDEX（同名重复跑会失败、但有版本守门不会重复跑）。

CREATE INDEX idx_session_events_at ON session_events (at);
CREATE INDEX idx_sessions_ended ON sessions (running, ended_at);
