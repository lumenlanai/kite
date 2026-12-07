-- v0.10.27 plan05：区分「云鸢自动返工」与「人点了重试」。
--
-- 2026-09-03 生产实撞：返工用尽后界面照规矩给出「重试」，点下去工单排回 queued，
-- 而派发闸每 20 秒拒一次 `attempt_limit`（自动返工的上限 MaxAttemptsPerWorkOrder=2）。
-- 工单在队列里躺了 17 分钟，界面显示「进行中 · 正在安排」，没有任何错误提示——
-- 用户被给了一个永远不会生效的按钮。
--
-- v0.10.11 已经在 HTTP 入口放开过一次（人在屏幕前，钱和判断都是他的），
-- 但那道放开挂在**入口**上，派发闸不知道这一次是人点的——换一条承载，校验就整个消失。
-- 这一列让那个事实跟着工单走。
ALTER TABLE work_orders
  ADD COLUMN manual_retries INT UNSIGNED NOT NULL DEFAULT 0;
