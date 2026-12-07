-- Retry old format failures once with the updated parser. Other failure types,
-- native records, deleted archives and trash are not candidates. A failed retry
-- remains failed; the background job does not repeatedly select it.
UPDATE session_archives
   SET record_state=NULL, record_source=NULL, record_version=NULL, record_items=NULL,
       record_digest=NULL, record_failure=NULL, record_at=NULL
 WHERE status='archived' AND state='active' AND record_state='failed'
   AND record_failure IN ('schema_invalid','message_loss')
   AND (record_source IS NULL OR record_source IN ('legacy','legacy_text'));
