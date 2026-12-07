-- 0027 审计统一 schema 加固 + 哈希链防篡改（v0.4.0 plan08 · 三级等保 E2/E12）。
-- 背景：0002 的 audit_log 只有 at/kind/machine_id/session_id/actor/detail 六列，缺等保 E2 要求的
-- source_ip/ua/target/result，且无防篡改链。本迁移扩字段 + 加 HMAC 哈希链（chain_seq/prev_hash/entry_hash），
-- 让审计 append-only 且任一条被改即可验出（VerifyChain）。
-- GTID-safe 通则（遵 0008 Error 3775 / 0014 / 0016 先例）：ADD COLUMN 一律常量 DEFAULT（禁表达式 DEFAULT）；
-- 时间默认用 NOW(6) 函数默认（RDS 允许，0015/0025 实证）；CREATE INDEX 由 schema_migrations 守门幂等。

ALTER TABLE audit_log ADD COLUMN source_ip  VARCHAR(64)  NOT NULL DEFAULT '';
ALTER TABLE audit_log ADD COLUMN ua         VARCHAR(255) NOT NULL DEFAULT '';
ALTER TABLE audit_log ADD COLUMN target     VARCHAR(512) NOT NULL DEFAULT '';
ALTER TABLE audit_log ADD COLUMN result     VARCHAR(16)  NOT NULL DEFAULT 'ok';
ALTER TABLE audit_log ADD COLUMN chain_seq  BIGINT       NOT NULL DEFAULT 0;
ALTER TABLE audit_log ADD COLUMN prev_hash  CHAR(64)     NOT NULL DEFAULT '';
ALTER TABLE audit_log ADD COLUMN entry_hash CHAR(64)     NOT NULL DEFAULT '';

CREATE INDEX idx_audit_chain  ON audit_log (chain_seq);
CREATE INDEX idx_audit_result ON audit_log (result);
CREATE INDEX idx_audit_actor  ON audit_log (actor);

-- 裁剪重锚：删最旧前缀后记被删段末条 (seq,hash) 作新 genesis，余下行从锚点起仍可验链不断裂
-- （E2 ≥180 天裁剪与 E12 防篡改共存）。单行表（id 恒 1），upsert 覆盖。
CREATE TABLE IF NOT EXISTS audit_chain_anchor (
  id          TINYINT     NOT NULL DEFAULT 1,
  anchor_seq  BIGINT      NOT NULL DEFAULT 0,
  anchor_hash CHAR(64)    NOT NULL DEFAULT '',
  updated_at  DATETIME(6) NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
