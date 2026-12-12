-- 220_external_processing.sql: a backfill's leftover model work done outside the app (Kairav,
-- 2026-12-12: "you do the backfill processing ... and the app skips that queue").
--
-- Reading a backfill through Workers AI used the whole free daily allowance and starved System 1
-- and dictation. A backfill run now says who does its model work:
--   * processing 'external' (the default for new runs): what the rules, seed templates and the
--     phone's txnTracker engine can't read is set aside as an external_item instead of going to a
--     model. A Claude session pulls the items (GET /external/items), answers them, and the server
--     files each answer through the same path a model answer takes (literal checks, dedupe,
--     proposal sources, templates drafted from the reading, the System 1 decision log).
--   * processing 'model': as before.
-- Only old items are set aside: an SMS or alert dated before the run started, a mail the triage
-- rules can't decide that is older than the run, and System 1 decisions for payments that happened
-- before it. Live messages keep using the models. released_at hands everything still waiting back
-- to the models (POST /external/release).
--
-- external_item: one per thing to read (kind + subject, unique per household).
--   sms_parse    subject 'raw_event:<id>'       parse_attempt.state is 'external' while it waits
--   email_triage subject 'gmail:<conn>:<id>'    the id leaves the mailbox queue; a "keep" answer
--                                                brings it back and the next sync fetches it
--   s1_decide    subject 'proposal:<id>'        decidePending skips the payment while it waits
-- states: pending -> answered (waiting for the sync or System 1 to use it) -> applied;
-- rejected (an answer failed the checks; pending again with the error), released, dropped (the
-- payment was filed before the answer came).
-- Owner-only: no grant to money_app.

BEGIN;

ALTER TABLE backfill_run
  ADD COLUMN processing  TEXT NOT NULL DEFAULT 'model' CHECK (processing IN ('model','external')),
  ADD COLUMN released_at TIMESTAMPTZ;
ALTER TABLE backfill_run ALTER COLUMN processing SET DEFAULT 'external';

ALTER TABLE parse_attempt DROP CONSTRAINT IF EXISTS parse_attempt_state_check;
ALTER TABLE parse_attempt ADD CONSTRAINT parse_attempt_state_check
  CHECK (state IN ('pending','parsed','not_txn','failed','external'));

CREATE TABLE external_item (
  id           BIGSERIAL PRIMARY KEY,
  household_id BIGINT NOT NULL REFERENCES household(id),
  run_id       BIGINT REFERENCES backfill_run(id),
  kind         TEXT NOT NULL CHECK (kind IN ('sms_parse','email_triage','s1_decide')),
  subject      TEXT NOT NULL,
  input        JSONB NOT NULL,
  input_hash   TEXT NOT NULL DEFAULT '',
  state        TEXT NOT NULL DEFAULT 'pending'
               CHECK (state IN ('pending','answered','applied','released','dropped')),
  answer       JSONB,
  error        TEXT,
  attempts     INT NOT NULL DEFAULT 0,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  answered_at  TIMESTAMPTZ,
  applied_at   TIMESTAMPTZ,
  UNIQUE (household_id, kind, subject)
);
CREATE INDEX external_item_state_idx ON external_item (household_id, kind, state, id);

COMMIT;
