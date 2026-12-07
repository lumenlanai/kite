-- 0002 审计落库（[architecture §8] 全链路 audit from day0；[plan 05 WS-5]）。
-- 审计随会话历史一并持久化，relay 重启后审计流水不丢。
-- id 是纯自增主键（DB 生成），故用 AUTO_INCREMENT（区别于 app 控制的 session_events.seq）。

CREATE TABLE IF NOT EXISTS audit_log (
    id         BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
    at         DATETIME(6) NOT NULL,
    kind       VARCHAR(191) NOT NULL,
    machine_id VARCHAR(191) NOT NULL DEFAULT '',
    session_id VARCHAR(191) NOT NULL DEFAULT '',
    actor      VARCHAR(191) NOT NULL DEFAULT '',
    detail     TEXT NOT NULL
);

CREATE INDEX idx_audit_at ON audit_log (at DESC);
CREATE INDEX idx_audit_machine ON audit_log (machine_id);
CREATE INDEX idx_audit_session ON audit_log (session_id);
CREATE INDEX idx_audit_kind ON audit_log (kind);
