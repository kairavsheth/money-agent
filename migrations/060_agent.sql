-- 060_agent.sql: the agent loop (backend/agent).
--
-- agent_run: every pass and every question the agent worked on, with the model and the outcome.
-- agent_turn: Ask conversations, so a follow-up question knows what came before.
-- agent_note: what members told the agent (a card reply, "remember that..."); it reads them on
--   every run. Context lane: written directly, logged, and can be forgotten (undone).
-- agent_log (from 001): now says whose action it was, which run made it, and what undoes it.
-- Inbox kinds agent_insight and agent_question are the cards the agent writes.
-- All system-only: the API reads them for the calling member with an explicit member filter.

BEGIN;

CREATE TABLE agent_run (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  kind          TEXT NOT NULL CHECK (kind IN ('events','daily','weekly','ask','card_reply')),
  started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  finished_at   TIMESTAMPTZ,
  model         TEXT,
  ok            BOOLEAN,
  error         TEXT,
  steps         INT NOT NULL DEFAULT 0,
  tool_calls    INT NOT NULL DEFAULT 0,
  cards         INT NOT NULL DEFAULT 0,
  summary       TEXT
);
CREATE INDEX agent_run_member_idx ON agent_run (member_id, kind, started_at DESC);

CREATE TABLE agent_turn (
  id              BIGSERIAL PRIMARY KEY,
  household_id    BIGINT NOT NULL REFERENCES household(id),
  member_id       BIGINT NOT NULL REFERENCES member(id),
  conversation_id BIGINT NOT NULL,           -- the id of the conversation's first turn
  role            TEXT NOT NULL CHECK (role IN ('user','assistant')),
  text            TEXT NOT NULL,
  entry_ids       BIGINT[] NOT NULL DEFAULT '{}',
  run_id          BIGINT REFERENCES agent_run(id),
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX agent_turn_conv_idx ON agent_turn (conversation_id, id);

CREATE TABLE agent_note (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  text          TEXT NOT NULL CHECK (length(text) BETWEEN 1 AND 500),
  entry_ids     BIGINT[] NOT NULL DEFAULT '{}',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  forgotten_at  TIMESTAMPTZ
);
CREATE INDEX agent_note_member_idx ON agent_note (member_id) WHERE forgotten_at IS NULL;

ALTER TABLE agent_log
  ADD COLUMN member_id  BIGINT REFERENCES member(id),
  ADD COLUMN run_id     BIGINT REFERENCES agent_run(id),
  ADD COLUMN summary    TEXT,
  ADD COLUMN undo       JSONB,
  ADD COLUMN undone_at  TIMESTAMPTZ;
CREATE INDEX agent_log_member_idx ON agent_log (member_id, at DESC);

-- Copied from 033: keeps the existing kinds and adds the agent's cards.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF def LIKE '%{%' THEN
    kinds := string_to_array(substring(def from '\{([a-z_,]*)\}'), ',');
  ELSE
    SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  END IF;
  kinds := kinds || ARRAY['agent_insight', 'agent_question'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
