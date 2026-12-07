-- v0.10.13 plan01：工单要说得出「这件活会动到什么」。
--
-- 缘由（2026-08-25 行动 ap_df7fdbc1 实撞）：无人值守执行体被派去建分支、迁改动、读真源，
-- 而授权决策此前完全落在 CLI 自己的放行档上。档位与工单要的动作对不上，于是五条命令
-- 全部撞审批墙、无人可批，它照常跑完 1h40m 交回一份「未完成」。
--
-- relay 是唯一派发者，也是唯一知道 owner / scope / 工单边界的那一层。要在**派发前**判掉
-- 「这件活要的动作面，这个执行单元拿不到」，工单和计划节点就得先能把它说出来。
--
-- 词表见 internal/wire/action_scope.go，刻意小：readOnly / workspaceWrite / vcsPush /
-- release / production / credentials / destructive。后四项里的 release / production /
-- credentials / destructive 是关键变更，任何档位都跳不过，必须停到人。
--
-- 空值语义 = 未声明，按既有行为处理（只读的活按 readOnly，要写的按 workspaceWrite）。
-- 存量行因此不需要回填：它们本来就都在这两档之内。
ALTER TABLE work_orders
  ADD COLUMN action_scopes_json JSON NULL;

ALTER TABLE action_plan_nodes
  ADD COLUMN action_scopes_json JSON NULL;
