-- 0003 接入凭证 + 机群注册表持久化（[plan 06 WS-B]：relay 重启韧性）。
-- 纯新增表（非破坏性，不 DROP/ALTER 现有）：
--   machine_tokens：per-machine token 落库——重启后原 token 仍 Verify 通过、owner/scope 不丢
--                   （根治 WS-A 重启后「无主→恒可见」跨租读泄露：owner 随 token 持久化）。
--   machines：机群注册表回填源——重启后 GET /v1/fleet 从此回填（online 不落库，等重连转 true）。

CREATE TABLE IF NOT EXISTS machine_tokens (
    token      VARCHAR(191) PRIMARY KEY,
    machine_id VARCHAR(191) NOT NULL,
    owner      VARCHAR(191) NOT NULL DEFAULT '',
    scope      JSON NOT NULL,
    issued_at  DATETIME(6) NOT NULL DEFAULT NOW(6),
    revoked    TINYINT(1) NOT NULL DEFAULT 0
);

CREATE INDEX idx_machine_tokens_machine ON machine_tokens (machine_id);
CREATE INDEX idx_machine_tokens_owner ON machine_tokens (owner);

CREATE TABLE IF NOT EXISTS machines (
    id        VARCHAR(191) PRIMARY KEY,
    hostname  VARCHAR(191) NOT NULL DEFAULT '',
    workspace TEXT NOT NULL,
    last_seen DATETIME(6) NOT NULL DEFAULT NOW(6)
);
