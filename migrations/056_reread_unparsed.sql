-- 056_reread_unparsed.sql: read again the messages the model fallback gave up on.
--
-- Until now the Qwen3 reading was cut off while it was still thinking (a 400-token budget), so most
-- unparsed SMS failed three times and were dropped. The fallback now has seed templates for the HDFC
-- wordings it missed, sets fund-house and refund notices aside, and gives the model room to answer.
-- Failed attempts go back to pending; the "Couldn't read this automatically" cards opened for them
-- now say which message it was (and close once it is read).

BEGIN;

UPDATE parse_attempt SET state = 'pending', attempts = 0, last_error = NULL, updated_at = now()
 WHERE state = 'failed';

UPDATE inbox_item i SET
  title = 'Couldn''t read this message'
          || COALESCE(' from ' || NULLIF(r.sender, ''), '')
          || ': ' || chr(8220)
          || left(regexp_replace(btrim(r.body_redacted), '\s+', ' ', 'g'), 140)
          || CASE WHEN length(regexp_replace(btrim(r.body_redacted), '\s+', ' ', 'g')) > 140 THEN chr(8230) ELSE '' END
          || chr(8221),
  payload = i.payload || jsonb_build_object('text', left(r.body_redacted, 600))
FROM raw_event r
WHERE i.kind = 'model_ask' AND i.status = 'open'
  AND i.dedupe_key = 'model_ask:sms_parse:raw_event:' || r.id;

COMMIT;
