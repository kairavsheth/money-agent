-- 002_member_secret.sql: personal details used to open password-protected statements.
--
-- Banks lock emailed statements with passwords built from the holder's date of birth, PAN, name or
-- mobile number. The backend keeps those details per member, sealed with AES-256-GCM under
-- SECRETS_KEY (Secret Manager); the database never sees them in the clear. Only the owner role (the
-- backend's system pool) reads this table: money_app has no grant and row-level security is on with
-- no policy, so member requests cannot read it even by mistake.

BEGIN;

CREATE TABLE member_secret (
  member_id     BIGINT PRIMARY KEY REFERENCES member(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  sealed        BYTEA NOT NULL,   -- nonce || AES-256-GCM(JSON identity), additional data "member_secret:<member_id>"
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE member_secret ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON member_secret FROM money_app;

COMMIT;
