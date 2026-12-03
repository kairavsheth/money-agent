-- 004_gate_parsers.sql: P2 confidence gate, autonomy ladder and template learning.
--  * a proposal remembers which category its money sits in now, so a later change (of an auto-post
--    or a statement line) moves it from there
--  * auto-posts are stamped, so the edit rate behind the autonomy ladder can be measured
--  * the gate's decisions on a policy (disable, widen) are logged
--  * a proposal names the template behind its parse (active, or the candidate an LLM parse drafted),
--    so the member's answer confirms or fails that template
--  * events no template could read wait in parse_attempt for the LLM fallback

BEGIN;

ALTER TABLE txn_proposal
  ADD COLUMN category_account_id BIGINT REFERENCES account(id),
  ADD COLUMN auto_posted_at      TIMESTAMPTZ,
  ADD COLUMN gate_reason         TEXT;
CREATE INDEX txn_proposal_auto_idx ON txn_proposal (household_id, auto_posted_at) WHERE auto_posted_at IS NOT NULL;

CREATE TABLE gate_policy_event (
  id          BIGSERIAL PRIMARY KEY,
  policy_id   BIGINT NOT NULL REFERENCES gate_policy(id),
  action      TEXT NOT NULL CHECK (action IN ('disabled','enabled','widened','proposed_widening')),
  reason      TEXT NOT NULL,
  stats       JSONB NOT NULL DEFAULT '{}',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE txn_proposal
  ADD COLUMN drafted_template_id BIGINT REFERENCES parser_template(id);

-- One drafted wording per kind: a second LLM parse of the same shape counts toward the same candidate.
CREATE UNIQUE INDEX parser_template_pattern_key ON parser_template (doc_kind, (spec->>'pattern'));
CREATE INDEX parser_template_active_idx ON parser_template (status) WHERE status = 'active';

-- Phone events that arrived without a parse. Server templates are tried first, then the LLM.
CREATE TABLE parse_attempt (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  device_id     BIGINT REFERENCES member_device(id),
  state         TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','parsed','not_txn','failed')),
  attempts      INT NOT NULL DEFAULT 0,
  last_error    TEXT,
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX parse_attempt_pending_idx ON parse_attempt (updated_at) WHERE state = 'pending';
-- The fallback runs on the owner role, like capture; the app role has no business here.

-- Inbox items the gate and the digest open.
ALTER TABLE inbox_item DROP CONSTRAINT inbox_item_kind_check;
ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('missing_transaction','books_mismatch',
  'registry_prompt','splitwise_mismatch','unsupported_currency','sync_error',
  'gate_disabled','gate_widened','digest'));

COMMIT;
