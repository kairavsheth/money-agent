-- 510_day_only_duplicates.sql: a late SMS that states the day (kept as the day's start) and the
-- bank's e-mail alert for the same spend, which says the time, became two payments: HDFC card 1102
-- ₹5,539 at Swiggy on 14 Apr 2026, asked again as "needs a category" on 17 Dec (Kairav). Capture
-- now matches a day-only side against any time that day; this merges the pairs already made. The
-- later report becomes a repeat of the first (its source), and the first takes the stated time.
CREATE TEMP TABLE day_only_dup ON COMMIT DROP AS
SELECT DISTINCT ON (b.id) a.id AS keep_id, b.id AS dup_id, b.raw_event_id AS dup_raw, b.household_id,
       b.occurred_at AS stated_at
FROM txn_proposal a
JOIN raw_event ra ON ra.id = a.raw_event_id
JOIN txn_proposal b ON b.household_id = a.household_id AND b.id > a.id
  AND b.amount_paise = a.amount_paise AND b.direction = a.direction
  AND b.registry_id IS NOT DISTINCT FROM a.registry_id AND b.occurred_on = a.occurred_on
JOIN raw_event rb ON rb.id = b.raw_event_id
WHERE a.occurred_at IN (a.occurred_on::timestamp AT TIME ZONE 'Asia/Kolkata',
                        (a.occurred_on::timestamp + interval '12 hours') AT TIME ZONE 'Asia/Kolkata')
  AND b.occurred_at <> a.occurred_at
  AND ra.source <> rb.source
  AND a.status <> 'rejected'
  AND b.status = 'pending' AND b.entry_id IS NULL
  AND (a.reference IS NULL OR b.reference IS NULL OR a.reference = b.reference)
ORDER BY b.id, a.id;

INSERT INTO proposal_evidence (proposal_id, raw_event_id, household_id, kind)
SELECT keep_id, dup_raw, household_id, 'repeat' FROM day_only_dup
ON CONFLICT DO NOTHING;

UPDATE txn_proposal p SET occurred_at = d.stated_at
FROM day_only_dup d WHERE p.id = d.keep_id
  AND p.occurred_at IN (p.occurred_on::timestamp AT TIME ZONE 'Asia/Kolkata',
                        (p.occurred_on::timestamp + interval '12 hours') AT TIME ZONE 'Asia/Kolkata');

UPDATE txn_proposal p SET status = 'rejected', decided_by = 'duplicate', decided_at = now(),
  note = COALESCE(p.note, 'Same payment as an earlier report that gave only the day')
FROM day_only_dup d WHERE p.id = d.dup_id;

UPDATE nudge n SET status = 'answered', answered_at = now(),
  answer = jsonb_build_object('duplicate_of', d.keep_id)
FROM day_only_dup d WHERE n.proposal_id = d.dup_id AND n.status IN ('pending', 'digested');

-- A digest whose payments are all answered now is done (capture.Digest does the same each evening).
UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
WHERE i.kind = 'digest' AND i.status = 'open'
  AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(COALESCE(i.payload->'items', '[]'::jsonb)) it
                  JOIN txn_proposal p ON p.id = (it->>'proposal_id')::bigint AND p.status = 'pending');
