-- 020_email_intake.sql: bank email intake (P2).
--
-- Gmail filters forward bank mail to an address on the owner's domain; a Cloudflare Email Worker
-- posts the raw message to POST /ingest/email. Each recipient address belongs to one member
-- (email_route). The raw message is kept in R2 (mail/raw/<sha256>.eml) and Postgres holds a pointer
-- (email_message). Every email is one raw_event with source 'email'; alert text reaches the ledger
-- later through the parsers. Statement attachments (password-protected PDFs, or CSV/Excel as a
-- fallback) are tracked in email_attachment until they are imported into a registry account.

BEGIN;

CREATE TABLE email_route (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  address       TEXT NOT NULL UNIQUE CHECK (address = lower(address) AND address LIKE '%_@_%'),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row per email received: the pointer to the raw message in R2. The raw_event holds the
-- redacted text; this row holds what is needed to find and re-read the original.
CREATE TABLE email_message (
  raw_event_id   BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id   BIGINT NOT NULL REFERENCES household(id),
  member_id      BIGINT NOT NULL REFERENCES member(id),
  envelope_from  TEXT NOT NULL,
  envelope_to    TEXT NOT NULL,
  header_from    TEXT NOT NULL DEFAULT '',      -- the bank's From address (Gmail keeps it when forwarding)
  subject        TEXT NOT NULL DEFAULT '',      -- redacted
  message_id     TEXT,
  sent_at        TIMESTAMPTZ,
  object_key     TEXT NOT NULL,                 -- R2 key of the raw message
  size_bytes     INT NOT NULL,
  kind           TEXT NOT NULL CHECK (kind IN ('statement','alert','other')),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX email_message_member_idx ON email_message (household_id, member_id, created_at);

-- Attachments that might be statements. status moves forward as they are read and imported; the
-- importable bytes are in R2 (object_key) so a later retry needs no access to the email again.
CREATE TABLE email_attachment (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  member_id            BIGINT NOT NULL REFERENCES member(id),
  raw_event_id         BIGINT NOT NULL REFERENCES email_message(raw_event_id),
  part                 INT NOT NULL,             -- position among the email's attachments
  file_name            TEXT NOT NULL DEFAULT '',
  content_type         TEXT NOT NULL DEFAULT '',
  sha256               TEXT NOT NULL,
  size_bytes           INT NOT NULL,
  object_key           TEXT NOT NULL,
  status               TEXT NOT NULL DEFAULT 'pending' CHECK (status IN (
                         'pending',       -- not read yet (waits for /tick, e.g. for docling)
                         'imported',      -- posted into registry_id by statement_import_id
                         'locked',        -- no password built from the hint and stored details opened it
                         'unmatched',     -- read, but which registry account it belongs to is unclear
                         'unreadable',    -- not a statement we can read
                         'ignored')),     -- not a statement (no statement words, did not parse)
  registry_id          BIGINT REFERENCES account_registry(id),
  statement_import_id  BIGINT REFERENCES statement_import(id),
  detail               JSONB NOT NULL DEFAULT '{}',   -- last error, account last 4 found, candidates
  attempts             INT NOT NULL DEFAULT 0,
  last_attempt_at      TIMESTAMPTZ,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (raw_event_id, part)
);
CREATE INDEX email_attachment_status_idx ON email_attachment (status) WHERE status IN ('pending','locked');

-- Inbox kinds for statements that need a person. Appended to whatever the constraint allows by now,
-- so other migrations' kinds are kept.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  kinds := kinds || ARRAY['statement_locked','statement_unmatched','statement_unreadable'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE format('ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind = ANY (%L::text[]))', kinds);
END $$;

-- Row-level security: a member sees their own routes, emails and attachments. Writes come from the
-- system role (the ingest endpoint authenticates the Worker, not a member).
ALTER TABLE email_route ENABLE ROW LEVEL SECURITY;
CREATE POLICY email_route_own ON email_route FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON email_route TO money_app;

ALTER TABLE email_message ENABLE ROW LEVEL SECURITY;
CREATE POLICY email_message_own ON email_message FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON email_message TO money_app;

ALTER TABLE email_attachment ENABLE ROW LEVEL SECURITY;
CREATE POLICY email_attachment_own ON email_attachment FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON email_attachment TO money_app;

COMMIT;
