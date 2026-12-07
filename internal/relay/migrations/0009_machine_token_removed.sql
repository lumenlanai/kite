-- 0009 永久移除标记（[plan 12 WS-12 / #12]：区分「轮换」与「永久移除」）。
--
-- 背景：从 web「删机器」整条移除链路此前未闭环——revoke 只标 token revoked + 标离线，
-- daemon 下次重连被 401 后会**自动重走设备授权 re-enroll**（healAuth），把自己重新加回来，
-- 与「移除」意图冲突（删了又自己来，且新 enroll 留重复机器条目）。
--
-- 本列在 token 维度加 removed 标记：与 revoked 正交——
--   revoke（轮换/临时禁）：revoked=1、removed=0 → daemon 401 后 re-enroll 自愈（恢复在线）。
--   remove（永久移除）   ：revoked=1、removed=1 → daemon 401 带 reason=removed → 停服不复活。
-- relay 凭 daemon 出示的（已吊销）token 反查其机器是否 removed，决定 401 body 的 reason。
--
-- 默认 0（旧行 = 仅吊销/未移除，与历史 revoke 语义一致，向后兼容）。

ALTER TABLE machine_tokens ADD COLUMN removed TINYINT(1) NOT NULL DEFAULT 0;
