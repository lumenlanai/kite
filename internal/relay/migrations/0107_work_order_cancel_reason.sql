-- v0.10.32 C9：工单带上「为什么被取消」。
--
-- 缘由：节点状态此前既落库又每轮从「该节点最新一张工单」推导，而 cancelled 在库里分不清
-- 「这一步不做了」（用户取消 / 领队跳过 → 节点该是 skipped）和「这张单没派出去、要重来」
-- （relay 自己收回 → 节点该回 pending）。对账只能拒绝推断，两条路各自去写节点，写漏一处就是
-- 一个僵尸节点（v0.10.4 那次整场行动变僵尸就是这么来的）。
--
-- 现在仓储在同一事务里按唯一一张映射表回写绑定节点，取消的分流依据就是这一列：
-- step / discard / superseded / project；存量行为 NULL，映射表对它不动节点（与此前一致）。
ALTER TABLE work_orders
  ADD COLUMN cancel_reason VARCHAR(32) NULL AFTER state;
