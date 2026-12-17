-- 495_void_docling_lines.sql: the lines of three docling readings that 490 meant to take back.
--
-- 490 found a reading's line events by the received_at of its file event, as 460 and 480 did. But
-- a file read again keeps its first file event (from 16 Dec), so 490 matched none of the lines that
-- docling's readings of Nitin's August, October and November statements (9253) had added at 06:30
-- UTC today. Those lines are worded differently from the text layer's, so they are separate raw
-- events. The text layer's readings imported at 07:00 then booked the same payments a second time.
-- Their raw events all have the created_at of their import (one transaction each).

BEGIN;

INSERT INTO statement_void (raw_event_id, household_id, why)
SELECT r.id, r.household_id, 'docling reading of a combined statement, read again from the text layer'
FROM raw_event r
WHERE r.household_id = 1 AND r.source = 'csv' AND r.source_ref LIKE 'stmt:4:%'
  AND r.created_at IN ('2026-12-17 06:30:04.325688+00', '2026-12-17 06:30:09.806031+00', '2026-12-17 06:30:29.805525+00')
ON CONFLICT DO NOTHING;

COMMIT;
