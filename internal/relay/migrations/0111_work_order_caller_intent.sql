-- v0.12.0 C1：工单要记得住「调用方在派出去之前说清的那部分意图」。
--
-- 缘由：委托请求新增了关键动作声明（criticalActions，闭词表 merge / release / promote /
-- production / credentials / destructive，与知更 plan.CriticalAction 逐字一致）。声明了
-- 关键动作的那一步会**停在等人拍板上**，而那一段时间里 relay 可能重启、也可能过好几个
-- 小时；批准之后要重建那一次派发，用的必须是调用方原来那份意图。
--
-- 它与 resource_plan_json 的分界是「谁说的、什么时候说的」：资源计划在第一次派发时才
-- 写下（其中一半是目标机给的规范化路径与仓库指纹），而这一份在受理那一刻就有了。
-- 不落库就只能在批准之后拿默认值凑——gitRef 与独占资源会被**静默丢掉**，
-- 而「做不到就如实说，绝不静默丢」是本仓红线。
--
-- 内容（见 WorkOrderCallerIntent）：criticalActions / taskKind / readOnly / gitRef /
-- exclusiveResources。空值语义 = 存量工单与非委托工单，读回来是空声明，行为一字不改。
--
-- 🔴 声明**不是**授权：它翻成既有动作面（action_scopes_json）之后照旧走
-- unattendedScopeGate 与关键变更授权流程，一道闸都不少。这一列只记「调用方说了什么」。
ALTER TABLE work_orders
  ADD COLUMN caller_intent_json JSON NULL AFTER resource_plan_json;
