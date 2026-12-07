-- v0.14.7：会话是谁派的、为了什么（鹿灯 1.30.4 F16）。
--
-- 智能体经 MCP 派出的会话此前只记 started_via=mcp，与用户自己的会话混在一起，看不出是谁派的、为什么。
-- dispatched_by_session：派它的那个会话（会话内智能体经本地 MCP 起会话时由 relay 按调用身份填）；
-- dispatched_by_credential：派它的远程智能体凭据；dispatch_ref：调用方给的外部引用（如计划条目编号）；
-- dispatch_goal：一句话目的（展示给用户）。
--
-- 🔴 relay 权威：派发者由 relay 按调用身份记录，调用方自报的不作数。空 = 用户自己起的或更早的会话。
ALTER TABLE sessions ADD COLUMN dispatched_by_session VARCHAR(160) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN dispatched_by_credential VARCHAR(160) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN dispatch_ref VARCHAR(200) NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN dispatch_goal VARCHAR(800) NOT NULL DEFAULT '';
