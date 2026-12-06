-- 050_backfill.sql: read every source back to a date a member picks.
--
-- A member picks a date in the app; one backfill_run records it for the household. Then each source
-- reads back to that date on its own and the app shows how far each has got:
--  * Gmail: every active mailbox lists the mail between the date and what it has already read
--    (covered_from), a page per /tick, through the same two-pass triage as new mail. Only money mail
--    is fetched and kept; a message already stored is never fetched again.
--  * Splitwise: the first sync already reads the whole history, so the cursor is only moved back to
--    the date and the next sync re-checks every expense changed since; one already seen is skipped.
--  * Phones: each phone of the household reads its own SMS inbox back to the date and sends the bank
--    messages through POST /events like live ones (same client ids, so nothing is sent twice), then
--    reports what it did here. Android keeps no history of notifications, so those can't be read back.

BEGIN;

CREATE TABLE backfill_run (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  since         DATE NOT NULL,
  requested_by  BIGINT NOT NULL REFERENCES member(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX backfill_run_household ON backfill_run (household_id, id DESC);

-- What one phone did for a run.
CREATE TABLE backfill_device (
  run_id        BIGINT NOT NULL REFERENCES backfill_run(id),
  device_id     BIGINT NOT NULL REFERENCES member_device(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  scanned       INT NOT NULL DEFAULT 0,      -- SMS read from the phone's inbox
  captured      INT NOT NULL DEFAULT 0,      -- bank messages queued for /events
  oldest        TIMESTAMPTZ,                 -- the oldest SMS the phone still has
  note          TEXT,                        -- why it couldn't (no SMS permission, ...)
  started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at   TIMESTAMPTZ,
  PRIMARY KEY (run_id, device_id)
);

-- Gmail: covered_from is how far back the mailbox has been read (NULL until a look back finishes);
-- backfill_before bounds a look back to what isn't covered yet; backfill_listed counts the ids it found.
ALTER TABLE gmail_connection
  ADD COLUMN covered_from     TIMESTAMPTZ,
  ADD COLUMN backfill_before  TIMESTAMPTZ,
  ADD COLUMN backfill_listed  INT NOT NULL DEFAULT 0,
  ADD COLUMN backfill_run_id  BIGINT REFERENCES backfill_run(id);
UPDATE gmail_connection SET covered_from = backfill_after WHERE backfill_done;

-- Splitwise: the run the cursor was last moved back for, and when.
ALTER TABLE splitwise_connection
  ADD COLUMN backfill_run_id     BIGINT REFERENCES backfill_run(id),
  ADD COLUMN backfill_since      DATE;

ALTER TABLE backfill_run ENABLE ROW LEVEL SECURITY;
CREATE POLICY backfill_run_household ON backfill_run FOR SELECT USING (household_id = app_household());
GRANT SELECT ON backfill_run TO money_app;

ALTER TABLE backfill_device ENABLE ROW LEVEL SECURITY;
CREATE POLICY backfill_device_household ON backfill_device FOR SELECT USING (household_id = app_household());
GRANT SELECT ON backfill_device TO money_app;

COMMIT;
