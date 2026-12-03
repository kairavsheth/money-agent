-- 008_contexts.sql: P4 contexts (trips), bookings from email, and tagging.
--  * an email is read once for a booking (booking_email_check); a booking remembers how it was read,
--    its cancellation and the refund obligation it opened
--  * a proposed context carries a key, so the same booking, Splitwise group or out-of-city cluster is
--    never proposed twice (a rejected proposal stays rejected)
--  * a phone may name the active context a payment belongs to (txn_proposal.context_id); the entry is
--    tagged when it is posted
--  * a member saying "not part of this trip" is remembered, so the agent never tags it again
--  * inbox kinds for proposals, "was this part of the trip?" questions and budget alerts

BEGIN;

-- An email read for a booking (the processed marker). Keyed by the email's raw event; email_message
-- itself is created by a later migration, so this table points at raw_event.
CREATE TABLE booking_email_check (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  outcome       TEXT NOT NULL CHECK (outcome IN ('booking','cancellation','none','model_failed')),
  booking_id    BIGINT,
  checked_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- System work only (the tick job); members see their bookings, not this log.

ALTER TABLE booking
  ADD COLUMN read_by              TEXT NOT NULL DEFAULT 'template' CHECK (read_by IN ('template','model','user')),
  ADD COLUMN refund_paise         BIGINT CHECK (refund_paise >= 0),
  ADD COLUMN cancelled_at         TIMESTAMPTZ,
  ADD COLUMN cancel_raw_event_id  BIGINT REFERENCES raw_event(id),
  ADD COLUMN obligation_id        BIGINT REFERENCES obligation(id);
-- One booking per reference: a reminder or a resent confirmation is the same booking.
CREATE UNIQUE INDEX booking_pnr_idx ON booking (household_id, kind, lower(pnr)) WHERE pnr IS NOT NULL;
CREATE INDEX booking_context_idx ON booking (household_id) WHERE context_id IS NULL AND status = 'booked';

ALTER TABLE context ADD COLUMN proposal_key TEXT;
CREATE UNIQUE INDEX context_proposal_key_idx ON context (household_id, proposal_key) WHERE proposal_key IS NOT NULL;
CREATE INDEX context_active_idx ON context (household_id) WHERE status = 'active';
CREATE UNIQUE INDEX context_member_unique_idx ON context_member (context_id, member_id) WHERE member_id IS NOT NULL;

ALTER TABLE txn_proposal ADD COLUMN context_id BIGINT REFERENCES context(id);

CREATE INDEX txn_context_context_idx ON txn_context (context_id);

-- "Not part of this context", said by a member: the agent never tags the entry to it again.
CREATE TABLE txn_context_excluded (
  entry_id    BIGINT NOT NULL REFERENCES journal_entry(id),
  context_id  BIGINT NOT NULL REFERENCES context(id),
  member_id   BIGINT REFERENCES member(id),
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (entry_id, context_id)
);
ALTER TABLE txn_context_excluded ENABLE ROW LEVEL SECURITY;
CREATE POLICY txn_context_excluded_visible ON txn_context_excluded FOR SELECT USING (can_see_entry(entry_id));
GRANT SELECT ON txn_context_excluded TO money_app;

-- Inbox kinds. Appended to whatever the constraint allows by now (any form), written back as a
-- quoted IN list.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['context_proposed','context_question','context_budget'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
