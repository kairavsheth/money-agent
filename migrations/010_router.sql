-- 010_router.sql: the model router's call log, evaluations, labelled examples and shadow queue.
--
-- Every model call goes through backend/router, which writes one model_call row per attempt
-- (step-ups and shadow calls included). Confirmed and edited answers become labelled_example rows;
-- each one scores the calls made about the same subject, and model_eval keeps each model's rolling
-- accuracy and calibration per task, with its promotion state. Shadow calls are queued here and run
-- from /tick, never on the user's critical path.
--
-- Only the backend's system pool (the owner role) touches these tables: money_app has no grant and
-- row-level security is on with no policy, as for member_secret. Inputs and outputs are redacted text.

BEGIN;

CREATE TABLE model_call (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  task_id        TEXT NOT NULL,
  model_id       TEXT NOT NULL,
  provider       TEXT NOT NULL,
  subject        TEXT,                        -- what the call is about, e.g. 'raw_event:42'; labels attach here
  attempt        INT NOT NULL DEFAULT 0,      -- 0 for the first model tried; n for the n-th step-up
  shadow         BOOLEAN NOT NULL DEFAULT false,
  tokens_in      INT NOT NULL DEFAULT 0,
  tokens_out     INT NOT NULL DEFAULT 0,
  audio_ms       BIGINT NOT NULL DEFAULT 0,
  cost_nanousd   BIGINT NOT NULL DEFAULT 0,   -- list price, nano-USD; budgets sum this
  latency_ms     INT NOT NULL DEFAULT 0,
  outcome        TEXT NOT NULL CHECK (outcome IN ('ok','invalid','low_confidence','error','rate_limited','timeout')),
  error          TEXT,
  output         JSONB,
  confidence     NUMERIC(5,4),
  correct        BOOLEAN,                     -- set when a labelled example for the subject arrives
  scored_at      TIMESTAMPTZ
);
CREATE INDEX model_call_model_at ON model_call (model_id, at DESC);
CREATE INDEX model_call_provider_at ON model_call (provider, at);
CREATE INDEX model_call_subject ON model_call (household_id, task_id, subject) WHERE subject IS NOT NULL;
CREATE INDEX model_call_scored ON model_call (task_id, model_id, at DESC) WHERE correct IS NOT NULL;

-- One row per (task, model): rolling accuracy over the last 500 scored calls, and promotion state.
-- trial: used in the task's listed order (or shadow only, for a candidate model);
-- promoted: 200+ examples at or above the floor, ranked cheapest first;
-- pending_approval: a money task waiting for the owner's approval to promote;
-- demoted: rolling accuracy fell below the floor; shadow only until it recovers.
CREATE TABLE model_eval (
  task_id           TEXT NOT NULL,
  model_id          TEXT NOT NULL,
  n                 INT NOT NULL DEFAULT 0,
  correct           INT NOT NULL DEFAULT 0,
  accuracy          NUMERIC(5,4) NOT NULL DEFAULT 0,
  brier             NUMERIC(5,4),             -- calibration: mean (confidence - correct)^2; NULL without confidences
  last_scored_at    TIMESTAMPTZ,
  state             TEXT NOT NULL DEFAULT 'trial' CHECK (state IN ('trial','pending_approval','promoted','demoted')),
  state_changed_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  approved_by       BIGINT REFERENCES member(id),
  approved_at       TIMESTAMPTZ,
  PRIMARY KEY (task_id, model_id)
);

-- A confirmed or edited answer. A later edit of the same subject replaces the answer and rescores.
CREATE TABLE labelled_example (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  task_id       TEXT NOT NULL,
  subject       TEXT NOT NULL,
  input         TEXT NOT NULL,               -- redacted
  answer        JSONB NOT NULL,
  source        TEXT NOT NULL CHECK (source IN ('confirmed','edited')),
  member_id     BIGINT REFERENCES member(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, task_id, subject)
);

CREATE TABLE model_shadow (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  task_id       TEXT NOT NULL,
  model_id      TEXT NOT NULL,
  subject       TEXT,
  system        TEXT NOT NULL DEFAULT '',
  input         TEXT NOT NULL,               -- redacted
  schema        JSONB,
  live_call_id  BIGINT NOT NULL REFERENCES model_call(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  status        TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued','claimed','done','skipped')),
  claimed_at    TIMESTAMPTZ,
  call_id       BIGINT REFERENCES model_call(id),
  note          TEXT
);
CREATE INDEX model_shadow_queued ON model_shadow (created_at) WHERE status IN ('queued','claimed');

ALTER TABLE model_call ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_eval ENABLE ROW LEVEL SECURITY;
ALTER TABLE labelled_example ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_shadow ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON model_call, model_eval, labelled_example, model_shadow FROM money_app;

-- Inbox items the router opens: an ask when every candidate failed on a money task (nothing is
-- guessed), and a request to approve promoting a model on a money task.
-- Appended to whatever the constraint allows by now, so other migrations' kinds are kept.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  -- The definition lists kinds either quoted (ARRAY['a'::text, ...]) or as an array literal ('{a,b}').
  IF def LIKE '%{%' THEN
    kinds := string_to_array(substring(def from '\{([a-z_,]*)\}'), ',');
  ELSE
    SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  END IF;
  kinds := kinds || ARRAY['model_ask','model_promotion'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  -- Written as an IN list so the definition keeps quoted kinds, which later migrations can read.
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
