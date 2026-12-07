-- 0028 敏感数据加密落库（v0.4.0 plan08 · 三级等保 E4）：per-machine token + 手机号 加密 + 确定性查找键。
-- 明文不落库：旧 PK token 列回填后改存非机密派生值 'h_'+hmac；真值落 *_enc（AES-256-GCM）。手机号同理，
-- 旧明文列回填后写 ''。查找改走确定性 *_hmac（HMAC-SHA256，同明文恒同键）。回填由 backfillSecrets
-- （Go 启动调用，幂等 + 批 LIMIT）做，不在 SQL 里（避免 GTID 大事务）。
-- GTID-safe：ADD COLUMN 一律常量 DEFAULT（禁表达式 DEFAULT）；VARBINARY 列允许 NULL（无默认即可）。

ALTER TABLE machine_tokens        ADD COLUMN token_hmac CHAR(64)       NOT NULL DEFAULT '';
ALTER TABLE machine_tokens        ADD COLUMN token_enc  VARBINARY(512) NULL;
CREATE INDEX idx_machine_tokens_hmac ON machine_tokens (token_hmac);

ALTER TABLE machine_shares        ADD COLUMN sharer_phone_hmac  CHAR(64)       NOT NULL DEFAULT '';
ALTER TABLE machine_shares        ADD COLUMN sharer_phone_enc   VARBINARY(128) NULL;
ALTER TABLE machine_shares        ADD COLUMN grantee_phone_hmac CHAR(64)       NOT NULL DEFAULT '';
ALTER TABLE machine_shares        ADD COLUMN grantee_phone_enc  VARBINARY(128) NULL;
ALTER TABLE machine_share_invites ADD COLUMN grantee_phone_hmac CHAR(64)       NOT NULL DEFAULT '';
ALTER TABLE machine_share_invites ADD COLUMN grantee_phone_enc  VARBINARY(128) NULL;

CREATE INDEX idx_shares_grantee_hmac ON machine_shares (grantee_phone_hmac);
CREATE INDEX idx_invite_phone_hmac   ON machine_share_invites (grantee_phone_hmac);
