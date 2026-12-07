-- 送达行真正交出的时刻：排队条交出的消息 created_at 仍是首次受理（进排队条）的时刻，
-- 对话里气泡的位置要按交出的时刻排。只加一列，可空，不回填。
ALTER TABLE session_deliveries
  ADD COLUMN sent_at DATETIME(6) NULL;
