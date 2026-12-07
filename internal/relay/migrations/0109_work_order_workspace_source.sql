-- v0.11.7 C6：工单带上「这个工作目录是怎么来的」。
--
-- 缘由：此前工单上只有 workspace 一个结果，没有来历。「调用方给死的绝对路径」与
-- 「云鸢在目标机上解析出来的目录」在库里长得一模一样，而两者错了以后的追责完全不同——
-- 前者是调用方给错了，后者是云鸢挑错了 checkout。route 换机器一并换目录之后，
-- 这一列是唯一能回答「这一次的目录是谁定的、走的哪一步」的地方。
--
-- 取值：caller / memory / scan / clone / pending（见 workspace_resolution.go）。
-- 存量行为 NULL，一律按 caller 读——它们确实都是调用方给的。
ALTER TABLE work_orders
  ADD COLUMN workspace_source VARCHAR(16) NULL AFTER workspace;
