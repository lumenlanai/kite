-- Retain the original UTF-8 byte length after terminal body erasure.
ALTER TABLE session_deliveries ADD COLUMN text_length INT NOT NULL DEFAULT 0;
UPDATE session_deliveries SET text_length=OCTET_LENGTH(text) WHERE text_length=0 AND text<>'';
UPDATE session_deliveries SET text='' WHERE state NOT IN ('pending','inflight');
