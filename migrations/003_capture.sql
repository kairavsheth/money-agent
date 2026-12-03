-- 003_capture.sql: P1 capture and nudges.
--  * phones may sign with an Android Keystore P-256 key (hardware-backed on every supported phone)
--    as well as Ed25519
--  * a captured SMS or notification becomes a proposal tied to the registry account it names
--  * one bank transaction is posted once, whichever source sees it first: a statement line or a
--    later capture that matches an existing entry is linked to it instead of posting again
--  * device heartbeats

BEGIN;

ALTER TABLE member_device ADD COLUMN key_alg TEXT NOT NULL DEFAULT 'ed25519'
  CHECK (key_alg IN ('ed25519','p256'));
ALTER TABLE member_device DROP CONSTRAINT member_device_public_key_check;
-- Ed25519: the raw 32-byte key. P-256: the 65-byte uncompressed point.
ALTER TABLE member_device ADD CONSTRAINT member_device_key_shape CHECK (
  (key_alg = 'ed25519' AND length(public_key) = 32) OR (key_alg = 'p256' AND length(public_key) = 65));

ALTER TABLE txn_proposal
  ADD COLUMN registry_id   BIGINT REFERENCES account_registry(id),   -- NULL until the account is known
  ADD COLUMN reference     TEXT,                                      -- UTR / RRN / approval code
  ADD COLUMN occurred_at   TIMESTAMPTZ,
  ADD COLUMN device_id     BIGINT REFERENCES member_device(id),
  ADD COLUMN place_id      BIGINT REFERENCES place(id),
  ADD COLUMN note          TEXT;
CREATE INDEX txn_proposal_match_idx ON txn_proposal (household_id, registry_id, amount_paise, occurred_on);

-- A source that confirms an entry another source already posted (a statement line for a captured
-- payment, or the same payment seen again). Append-only like the ledger.
CREATE TABLE raw_event_entry (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  entry_id      BIGINT NOT NULL REFERENCES journal_entry(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  kind          TEXT NOT NULL CHECK (kind IN ('statement_line','capture')),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX raw_event_entry_entry_idx ON raw_event_entry (entry_id);
CREATE TRIGGER raw_event_entry_immutable BEFORE UPDATE OR DELETE ON raw_event_entry
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();
ALTER TABLE raw_event_entry ENABLE ROW LEVEL SECURITY;
CREATE POLICY raw_event_entry_visible ON raw_event_entry USING (household_id = app_household() AND can_see_entry(entry_id));
GRANT SELECT, INSERT ON raw_event_entry TO money_app;

CREATE INDEX nudge_pending_idx ON nudge (household_id, member_id) WHERE status = 'pending';

COMMIT;
