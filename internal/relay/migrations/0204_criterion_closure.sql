-- 0204 达成条件的「本人收口」记号（v0.25.2 · C23）：本人确认达成（不带依据也算闭合）、本人放弃这一条。
--
-- closure_json = {"kind":"attested"|"dropped","by":"user","via":"web"|"decision","at":"…"}；NULL = 没有。
-- state 列已够放 'dropped'（VARCHAR(8)），不改。纯加法，旧版 relay 读不到这列也不受影响。
ALTER TABLE agent_task_criteria ADD COLUMN closure_json JSON NULL;
