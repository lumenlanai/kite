-- v0.10.8 plan 11 §2：记忆自己要说得出「被读过几次、被改过几次、上次什么时候被读到」。
--
-- 缘由：用户 2026-08-24——「记忆本身也要支持查看次数、修改次数等等统计」。
-- 没有这三样，「高频访问的记忆」就无从谈起，而那正是判断「哪条还在被用、哪条已经腐了」
-- 的第一手依据。
--
-- 「被读到」的口径只有一处：**经工具面检索命中并真的回给了调用方的那些条目**。
-- 界面上的浏览不计——那是用户在看自己的记忆，不是记忆在被使用；两者混进同一个计数，
-- 「高频」就再也读不出「智能体常拿它当依据」这层意思了。
ALTER TABLE memories
  ADD COLUMN read_count   INT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN revise_count INT UNSIGNED NOT NULL DEFAULT 0,
  ADD COLUMN last_read_at DATETIME(6) NULL DEFAULT NULL;

-- 「最常用的先给我」要走得动索引：owner + state 定位到这个账号在用的那些，再按次数倒序。
CREATE INDEX idx_memories_owner_reads ON memories (owner, state, read_count);
