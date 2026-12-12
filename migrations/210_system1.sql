-- 210_system1.sql: System 1 stages A and B (Kairav, 2026-12-11, "System 1 model driving the app UI").
--
--  * assoc: the related-history graph, one edge table of decayed counts (60-day half-life, the
--    same as chips). Edges come from filed payments, in the same transaction as the filing (a
--    trigger on txn_proposal):
--      merchant -> category | for | person | group | plan | account   (rel 'filed')
--      place    -> plan | merchant                                     (rel 'filed' / 'paid_at')
--      person   -> group                                               (rel 'splits_in')
--      merchant <-> merchant, the same member's payments on the same day (rel 'same_day')
--    weight is the decayed count as of last_at; read it as weight * 0.5 ^ (days since last_at / 60).
--    A re-filed payment takes its old answer's edges back out (at the time it was first counted, so
--    the decay matches) before the new answer goes in. No graph database: household scale.
--  * merchant_embedding: a vector per payee (the embed_text task), only used to find similar
--    merchants for a payee never filed before. real[] rather than pgvector: a household has a few
--    hundred payees, compared in Go.
--  * s1_decision: the decision log and the stored answers. One row per System 1 run on a subject
--    ('proposal:<id>'): the state it saw, the candidates, the probabilities, which model (NULL:
--    rules), what Go showed, and (filled when the payment is filed) what the member chose.
--  * s1_order: the stored card order per member (scores per card id), worked out ahead of time on
--    new events. Home reads it and never waits on a model.
--  * model_cost names the member for System 1 calls (subject 's1:m<member>:...').

BEGIN;

CREATE TABLE IF NOT EXISTS assoc (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  src_type      TEXT NOT NULL CHECK (src_type IN ('merchant','place','person')),
  src_id        TEXT NOT NULL,
  rel           TEXT NOT NULL CHECK (rel IN ('filed','paid_at','splits_in','same_day','note')),
  dst_type      TEXT NOT NULL CHECK (dst_type IN ('category','for','person','group','plan','account','merchant')),
  dst_id        TEXT NOT NULL,
  n             INT NOT NULL DEFAULT 0,
  weight        DOUBLE PRECISION NOT NULL DEFAULT 0,
  last_at       TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (household_id, src_type, src_id, rel, dst_type, dst_id)
);
CREATE INDEX IF NOT EXISTS assoc_dst_idx ON assoc (household_id, dst_type, dst_id);

-- assoc_add counts one more (delta 1) or one less (delta -1) at time at. A count dated before the
-- edge's last_at is decayed to last_at, so taking an old answer back out removes what it added.
CREATE OR REPLACE FUNCTION assoc_add(hh BIGINT, st TEXT, sid TEXT, rl TEXT, dt TEXT, did TEXT, delta INT, ts TIMESTAMPTZ)
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
  IF sid IS NULL OR sid = '' OR did IS NULL OR did = '' THEN
    RETURN;
  END IF;
  IF delta > 0 THEN
    INSERT INTO assoc AS a (household_id, src_type, src_id, rel, dst_type, dst_id, n, weight, last_at)
    VALUES (hh, st, sid, rl, dt, did, 1, 1, ts)
    ON CONFLICT (household_id, src_type, src_id, rel, dst_type, dst_id) DO UPDATE SET
      n = a.n + 1,
      weight = CASE WHEN EXCLUDED.last_at >= a.last_at
        THEN a.weight * power(0.5, extract(epoch FROM EXCLUDED.last_at - a.last_at) / 86400 / 60) + 1
        ELSE a.weight + power(0.5, extract(epoch FROM a.last_at - EXCLUDED.last_at) / 86400 / 60) END,
      last_at = GREATEST(a.last_at, EXCLUDED.last_at);
  ELSE
    UPDATE assoc a SET
      n = a.n - 1,
      weight = GREATEST(0, CASE WHEN ts >= a.last_at
        THEN a.weight * power(0.5, extract(epoch FROM ts - a.last_at) / 86400 / 60) - 1
        ELSE a.weight - power(0.5, extract(epoch FROM a.last_at - ts) / 86400 / 60) END),
      last_at = GREATEST(a.last_at, ts)
    WHERE a.household_id = hh AND a.src_type = st AND a.src_id = sid AND a.rel = rl AND a.dst_type = dt AND a.dst_id = did;
    DELETE FROM assoc a
    WHERE a.household_id = hh AND a.src_type = st AND a.src_id = sid AND a.rel = rl AND a.dst_type = dt AND a.dst_id = did AND a.n <= 0;
  END IF;
END $$;

-- assoc_emit adds (sign 1) or removes (sign -1) every edge one filed payment makes. same_day adds
-- the merchant<->merchant edges with the member's other payments filed that day (only when adding;
-- before_id > 0 counts only payments with a smaller id, for the one-off backfill).
CREATE OR REPLACE FUNCTION assoc_emit(p txn_proposal, sgn INT, same_day BOOLEAN, before_id BIGINT)
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE
  ts   TIMESTAMPTZ := COALESCE(p.decided_at, p.created_at);
  m    TEXT := NULLIF(p.merchant_key, '');
  pl   TEXT := p.place_id::text;
  fk   TEXT;
  who  TEXT;
  y    RECORD;
BEGIN
  fk := CASE p.spent_for
    WHEN 'family' THEN 'family'
    WHEN 'shared' THEN 'shared'
    WHEN 'member' THEN 'member:' || COALESCE(p.spent_for_member_id, p.spent_by_member_id, p.member_id)
  END;
  IF m IS NOT NULL THEN
    PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'category', p.category_account_id::text, sgn, ts);
    IF p.direction = 'debit' THEN
      PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'for', fk, sgn, ts);
      PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'group', p.split_group_id::text, sgn, ts);
      PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'plan', p.context_id::text, sgn, ts);
    END IF;
    PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'account', p.registry_id::text, sgn, ts);
  END IF;
  IF p.direction = 'debit' THEN
    FOREACH who IN ARRAY COALESCE(p.split_with, '{}') LOOP
      IF m IS NOT NULL THEN
        PERFORM assoc_add(p.household_id, 'merchant', m, 'filed', 'person', who, sgn, ts);
      END IF;
      PERFORM assoc_add(p.household_id, 'person', who, 'splits_in', 'group', p.split_group_id::text, sgn, ts);
    END LOOP;
  END IF;
  IF pl IS NOT NULL THEN
    PERFORM assoc_add(p.household_id, 'place', pl, 'paid_at', 'merchant', m, sgn, ts);
    PERFORM assoc_add(p.household_id, 'place', pl, 'filed', 'plan', p.context_id::text, sgn, ts);
  END IF;
  IF same_day AND sgn > 0 AND m IS NOT NULL THEN
    FOR y IN SELECT DISTINCT o.merchant_key FROM txn_proposal o
      WHERE o.household_id = p.household_id AND o.member_id IS NOT DISTINCT FROM p.member_id AND o.id <> p.id
        AND o.occurred_on = p.occurred_on AND o.status IN ('confirmed','edited')
        AND o.merchant_key IS NOT NULL AND o.merchant_key <> '' AND o.merchant_key <> m
        AND (before_id = 0 OR o.id < before_id)
    LOOP
      PERFORM assoc_add(p.household_id, 'merchant', m, 'same_day', 'merchant', y.merchant_key, 1, ts);
      PERFORM assoc_add(p.household_id, 'merchant', y.merchant_key, 'same_day', 'merchant', m, 1, ts);
    END LOOP;
  END IF;
END $$;

CREATE TABLE IF NOT EXISTS s1_decision (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  member_id      BIGINT REFERENCES member(id),
  subject        TEXT NOT NULL,                 -- 'proposal:<id>'
  model          TEXT,                          -- NULL: no model answered, the rules decide
  model_call_id  BIGINT,
  state          JSONB NOT NULL DEFAULT '{}',   -- what the model was shown
  candidates     JSONB NOT NULL DEFAULT '{}',   -- per question, the option ids and what they fill
  result         JSONB NOT NULL DEFAULT '{}',   -- per question, option id -> probability
  shown          JSONB NOT NULL DEFAULT '{}',   -- what Go made of it (chips, group)
  outcome        JSONB,                         -- what the member filed
  outcome_at     TIMESTAMPTZ,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS s1_decision_subject_idx ON s1_decision (household_id, subject, id DESC);

CREATE TABLE IF NOT EXISTS s1_order (
  member_id     BIGINT PRIMARY KEY REFERENCES member(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  fingerprint   TEXT NOT NULL,                  -- the card ids it was worked out for
  scores        JSONB NOT NULL DEFAULT '{}',    -- card id -> 0..1, higher first
  model         TEXT,
  computed_at   TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS merchant_embedding (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  merchant_key  TEXT NOT NULL,
  name          TEXT NOT NULL,
  embedding     REAL[] NOT NULL,
  model         TEXT NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (household_id, merchant_key)
);

-- The filing trigger: the graph moves in the same transaction as the answer, and the decision log
-- learns what the member chose.
CREATE OR REPLACE FUNCTION assoc_on_proposal() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public AS $$
DECLARE
  was BOOLEAN := TG_OP = 'UPDATE' AND OLD.status IN ('confirmed','edited');
  now_filed BOOLEAN := NEW.status IN ('confirmed','edited');
  changed BOOLEAN := TG_OP = 'INSERT' OR
    (OLD.category_account_id, OLD.spent_for, OLD.spent_for_member_id, OLD.split_group_id, OLD.split_with,
     OLD.context_id, OLD.registry_id, OLD.place_id, OLD.merchant_key, OLD.direction)
    IS DISTINCT FROM
    (NEW.category_account_id, NEW.spent_for, NEW.spent_for_member_id, NEW.split_group_id, NEW.split_with,
     NEW.context_id, NEW.registry_id, NEW.place_id, NEW.merchant_key, NEW.direction);
BEGIN
  IF was AND (NOT now_filed OR changed) THEN
    PERFORM assoc_emit(OLD, -1, false, 0);
  END IF;
  IF now_filed AND (NOT was OR changed) THEN
    PERFORM assoc_emit(NEW, 1, NOT was, 0);
    UPDATE s1_decision d SET outcome = jsonb_build_object(
        'category', NEW.category_account_id, 'spent_for', NEW.spent_for, 'spent_for_member_id', NEW.spent_for_member_id,
        'split_group_id', NEW.split_group_id, 'split_with', to_jsonb(NEW.split_with), 'context_id', NEW.context_id,
        'status', NEW.status),
      outcome_at = COALESCE(NEW.decided_at, now())
    WHERE d.id = (SELECT max(x.id) FROM s1_decision x WHERE x.household_id = NEW.household_id AND x.subject = 'proposal:' || NEW.id);
  END IF;
  RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS txn_proposal_assoc ON txn_proposal;
CREATE TRIGGER txn_proposal_assoc AFTER INSERT OR UPDATE ON txn_proposal
  FOR EACH ROW EXECUTE FUNCTION assoc_on_proposal();

-- Backfill from every payment filed so far, oldest first.
DO $$
DECLARE r txn_proposal;
BEGIN
  FOR r IN SELECT * FROM txn_proposal WHERE status IN ('confirmed','edited') ORDER BY COALESCE(decided_at, created_at), id LOOP
    PERFORM assoc_emit(r, 1, true, r.id);
  END LOOP;
END $$;

CREATE OR REPLACE VIEW model_cost AS
SELECT c.household_id,
       date_trunc('month', c.at AT TIME ZONE 'Asia/Kolkata')::date AS month,
       c.task_id,
       COALESCE(r.member_id, s1.member_id) AS member_id,
       m.display_name AS member,
       count(*) AS calls,
       sum(c.tokens_in)::bigint AS tokens_in,
       sum(c.tokens_out)::bigint AS tokens_out,
       sum(c.cost_nanousd)::bigint AS cost_nanousd,
       round(sum(c.cost_nanousd) / 1e9, 4) AS cost_usd
FROM model_call c
LEFT JOIN agent_run r ON r.id = CASE WHEN c.subject ~ '^agent_run:[0-9]+$' THEN substring(c.subject FROM 11)::bigint END
LEFT JOIN LATERAL (SELECT substring(c.subject FROM '^s1:m([0-9]+):')::bigint AS member_id) s1 ON true
LEFT JOIN member m ON m.id = COALESCE(r.member_id, s1.member_id)
GROUP BY 1, 2, 3, 4, 5;

REVOKE ALL ON model_cost FROM PUBLIC;

COMMIT;
