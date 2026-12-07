-- v0.10.6 C5：领队重来一次时，界面要说得出上一次为什么没成。
--
-- 缘由（2026-08-22 生产实撞）：领队连着两轮都在第 180 秒被砍，界面上的计时从 2m14s
-- 归零回 2s，失败这件事一个字都没上界面。用户看到的是「进度倒退」，合理的理解只能是
-- 「它重新开始了」——而不是「上一次已经废了，这是第二次」。
--
-- outcome 只有 ok / failed / skipped，粒度不足以回答「为什么」。这里补一个**稳定原因码**
-- （timeout / target_unavailable / scope_denied / invalid_result_shape / process_failed …），
-- 与审计里那套码同源。relay 只存码不存话：界面按码查文案，认不出的码走兜底，
-- 内部错误原文仍留在 error_text 里给运维，不上界面。
ALTER TABLE action_lead_invocations
  ADD COLUMN reason_code VARCHAR(32) NOT NULL DEFAULT '';
