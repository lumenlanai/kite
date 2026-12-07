-- v0.14.3：这个会话是从哪里起的——网页、行动、智能体经 MCP，还是生态委托。
--
-- 缘由（用户 2026-09-28）：智能体经 MCP 要能看全账号下的所有会话、随时介入；
-- 看全的前提是分得清「谁起的」。此前网页起的和 MCP 起的会话 started_by 都是账号本人，
-- MCP 的来源只留在审计明细里，列表上分不出来。
--
-- 取值：web / action / mcp / delegate；空 = 更早的会话或无从判定（如实留空，不回填猜测值）。
--
-- 🔴 relay 权威：由 relay 按自己派发时的记录判定，daemon 回流值不作数（wire 字段不上线）。
-- 落库而不是只留内存：会话常常跨过 relay 重启，重启后列表仍要说得出来源。
ALTER TABLE sessions
  ADD COLUMN started_via VARCHAR(16) NOT NULL DEFAULT '';
