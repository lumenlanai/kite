-- 0001 会话历史持久化（[plan 05 WS-5]）。
-- sessions：会话注册表（含 endedAt/code，relay 重启回填 + 只读展示）。
-- session_events：按单调 seq 的归一化事件流（取代 200 环形缓存），payload 存整帧 JSON。
-- seq 是 app 控制的水位（从 MAX(seq) 恢复），故为普通 BIGINT，非 AUTO_INCREMENT。

CREATE TABLE IF NOT EXISTS sessions (
    id         VARCHAR(191) PRIMARY KEY,
    machine_id VARCHAR(191) NOT NULL,
    agent      VARCHAR(191) NOT NULL DEFAULT '',
    vendor     VARCHAR(191) NOT NULL DEFAULT '',
    workspace  TEXT NOT NULL,
    running    TINYINT(1) NOT NULL DEFAULT 1,
    started_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    ended_at   DATETIME(6) NULL,
    code       VARCHAR(191) NOT NULL DEFAULT ''
);

CREATE INDEX idx_sessions_machine ON sessions (machine_id);
CREATE INDEX idx_sessions_updated ON sessions (updated_at DESC);

CREATE TABLE IF NOT EXISTS session_events (
    session_id VARCHAR(191) NOT NULL,
    seq        BIGINT NOT NULL,
    type       VARCHAR(191) NOT NULL,
    payload    JSON NOT NULL,
    at         DATETIME(6) NOT NULL,
    PRIMARY KEY (session_id, seq)
);

CREATE INDEX idx_session_events_seq ON session_events (session_id, seq);
