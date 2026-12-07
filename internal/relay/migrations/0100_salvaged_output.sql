-- v0.10.24：执行体没按格式交回时，把它已经说出口的话留下来。
--
-- 2026-09-02 owner 的话：「没有返回格式的容错率太低，哪怕没有返回正确格式也可以让领队
-- 自省查看子智能体的输出和产物，而不是直接浪费产出。」
--
-- 在此之前，unattended_bad_shape 的处置是：工单 failed、零报告、result.Raw 一个字都不存、
-- 失败原因只进 daemon 日志。而一次调用是真金白银，失败也不等于什么都没做——它的 stdout
-- 可能是完整内容只是没套上信封，stderr 里往往写着为什么，工作区里甚至已经有了提交。
-- 领队本来能从这些材料里判断「这一步到底做成了什么」，却一样都拿不到。
ALTER TABLE action_attempt_receipts
  ADD COLUMN salvaged_output MEDIUMTEXT NULL,
  ADD COLUMN failure_detail VARCHAR(2048) NOT NULL DEFAULT '';
