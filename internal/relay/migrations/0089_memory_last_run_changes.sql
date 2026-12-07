-- v0.10.8 plan 07 §4③：一次整理跑完，要说得出**改了记忆的几条**。
--
-- 缘由：整理现在有两条路，它们能说出口的东西不一样——
--   · 提炼（headless）：读了多少条归档、用了多久；
--   · 治理（PTY，你自己跟它聊完的那一场）：没有「批次」这个概念，
--     「读了多少条归档」对它只能编。
--
-- 说得出的那件事是「这一轮改了几条记忆」：治理按 SourceRef=会话号数出来，
-- 提炼按这一轮真的落库的条数。两条路各数各的，口径不混。
ALTER TABLE memory_settings
  ADD COLUMN last_run_changes INT UNSIGNED NOT NULL DEFAULT 0;
