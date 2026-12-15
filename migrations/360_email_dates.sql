-- Mail is dated when the mailbox received it (Kairav 2026-12-15). Until now raw_event.received_at
-- for mail was the moment the sync read it, so a backfill put months of bank alert mail, and the
-- payments read from it, on the day it ran. Intake now uses Gmail's received time (else the Date
-- header); this corrects what is stored.
--
-- 1. Mail: received_at becomes the Date header's time where the stored time is later (raw_event is
--    otherwise never edited; only this column of misdated mail changes).
-- 2. Payments read from such mail move to that time, and so do their own ledger entries (the entry
--    and any category moves that carry the mail, dated the wrong day). journal_entry is otherwise
--    never edited; only the date of entries the bug misdated changes, nothing else.
-- 3. email_redate lists the moved payments: the settle job then checks each against the SMS or
--    notification of the same payment (missed before because the dates were apart) and leaves the
--    repeat out (capture.DropEmailRepeats), then empties the list.

ALTER TABLE raw_event DISABLE TRIGGER raw_event_immutable;
UPDATE raw_event r SET received_at = m.sent_at
FROM email_message m
WHERE m.raw_event_id = r.id AND r.source = 'email' AND m.sent_at IS NOT NULL
  AND m.sent_at < r.received_at - interval '1 hour';
ALTER TABLE raw_event ENABLE TRIGGER raw_event_immutable;

CREATE TABLE email_redate (
  proposal_id  BIGINT PRIMARY KEY REFERENCES txn_proposal(id),
  household_id BIGINT NOT NULL REFERENCES household(id),
  old_on       DATE NOT NULL
);
ALTER TABLE email_redate ENABLE ROW LEVEL SECURITY;

INSERT INTO email_redate (proposal_id, household_id, old_on)
SELECT p.id, p.household_id, p.occurred_on FROM txn_proposal p
JOIN raw_event r ON r.id = p.raw_event_id AND r.source = 'email'
WHERE p.occurred_at > r.received_at + interval '1 hour';

ALTER TABLE journal_entry DISABLE TRIGGER journal_entry_immutable;
UPDATE journal_entry e SET entry_date = (r.received_at AT TIME ZONE 'Asia/Kolkata')::date
FROM email_redate x
JOIN txn_proposal p ON p.id = x.proposal_id
JOIN raw_event r ON r.id = p.raw_event_id
WHERE (e.id = p.entry_id OR e.raw_event_id = p.raw_event_id) AND e.entry_date = x.old_on;
ALTER TABLE journal_entry ENABLE TRIGGER journal_entry_immutable;

UPDATE txn_proposal p SET occurred_at = r.received_at,
  occurred_on = (r.received_at AT TIME ZONE 'Asia/Kolkata')::date
FROM email_redate x, raw_event r
WHERE p.id = x.proposal_id AND r.id = p.raw_event_id;
