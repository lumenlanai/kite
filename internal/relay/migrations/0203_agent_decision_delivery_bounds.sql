-- v0.25.2：答复补送有上限。
--
-- 此前「已有结果、还没送到任何会话」的答复，每轮清扫都会再送一次，送不进去（比如对方电脑太旧收不到消息）
-- 也不落任何状态，于是永远重投。现在把这件事记在答复自己身上：
--   delivery_attempts  暂时失败已经尝试了几次；
--   delivery_next_at   下一次最早什么时候再送（清扫只拣到期的）；
--   undeliverable      不再送了，为什么：''（还在送 / 已送到）/ update_required / gave_up；
--   delivery_machine_id   「需更新」时被拒收的那台电脑，升级后按它直接查到要续送的答复；
--   delivery_last_error   最近一次失败的简码（目前只区分 main_asking：主对话停在提问上），提问结束时据此放回补送。
-- delivered_via 只表示「送到了」，undeliverable 只表示「不再送了」，两者互斥（仓储写入时校验）。
ALTER TABLE agent_decisions
  ADD COLUMN delivery_attempts INT NOT NULL DEFAULT 0,
  ADD COLUMN delivery_next_at DATETIME(3) NULL,
  ADD COLUMN undeliverable VARCHAR(32) NOT NULL DEFAULT '',
  ADD COLUMN delivery_machine_id VARCHAR(160) NOT NULL DEFAULT '',
  ADD COLUMN delivery_last_error VARCHAR(32) NOT NULL DEFAULT '',
  ADD KEY idx_agent_decisions_undeliverable (owner, undeliverable, delivery_machine_id);
