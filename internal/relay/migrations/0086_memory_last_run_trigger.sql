-- v0.10.7 C3：整理跑过之后，要说得出这一轮是谁触发的。
--
-- 缘由：这一版把「每天一次 / 闲下来的时候」真正接上调度器之后，整理会在用户没点的时候发生。
-- 跑在他自己的机器上、烧他自己的额度的事，不能悄悄地跑完就算了——界面上「上次整理」
-- 那一行必须说得出它是自动来的还是自己点的。
--
-- 取值与 memory_settings.cadence 同一套词：manual / daily / idle。
-- 旧行默认 manual：本列出现之前的每一轮整理都只可能来自那个手动入口。
ALTER TABLE memory_settings
  ADD COLUMN last_run_trigger VARCHAR(16) NOT NULL DEFAULT 'manual';
