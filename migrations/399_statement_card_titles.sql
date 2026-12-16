-- 399_statement_card_titles.sql: open statement cards name their file and sender in the title, as
-- new ones do (Kairav 2026-12-15: a list of "Which account is this emailed statement for?" cards
-- didn't say which file each was). Sender: the From header's display name, else its domain's label.

BEGIN;

UPDATE inbox_item i SET title = i.title || ' (' || concat_ws(' from ', NULLIF(i.payload->>'file_name', ''), NULLIF(
    COALESCE(CASE WHEN i.payload->>'from' LIKE '%<%' THEN NULLIF(btrim(split_part(i.payload->>'from', '<', 1), ' "'''), '') END,
             split_part(reverse(split_part(reverse(split_part(i.payload->>'from', '@', 2)), '.', 2)), '>', 1)), '')) || ')'
  WHERE i.status = 'open' AND i.kind IN ('statement_locked', 'statement_unmatched', 'statement_unreadable')
    AND i.title NOT LIKE '%)' AND (COALESCE(i.payload->>'file_name', '') <> '' OR COALESCE(i.payload->>'from', '') <> '');

COMMIT;
