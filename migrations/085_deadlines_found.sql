-- 085_deadlines_found.sql: family deadlines found from sources (H1).
--
-- Fee deadlines (school, college, exam) join the calendar. A deadline accepted from a found notice
-- keeps found_key (kind + issuer + last 4 of the policy / FD / folio number) so the next notice for
-- the same policy or deposit moves its date instead of adding a second one.

BEGIN;

ALTER TABLE family_deadline DROP CONSTRAINT family_deadline_kind_check;
ALTER TABLE family_deadline ADD CONSTRAINT family_deadline_kind_check
  CHECK (kind IN ('insurance_renewal','insurance_premium','fd_maturity','sip','property_tax','vehicle_insurance','puc','fee','other'));

ALTER TABLE family_deadline
  ADD COLUMN found_key            TEXT,
  ADD COLUMN source               TEXT NOT NULL DEFAULT 'manual' CHECK (source IN ('manual','found')),
  ADD COLUMN source_raw_event_id  BIGINT REFERENCES raw_event(id);

CREATE UNIQUE INDEX family_deadline_found_idx ON family_deadline (household_id, found_key) WHERE found_key IS NOT NULL;

COMMIT;
