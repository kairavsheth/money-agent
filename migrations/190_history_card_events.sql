-- 190_history_card_events.sql: History that reads at a glance, and the card event log
-- (Kairav, 2026-12-10, "Widgets and UI rework", PR 1).
--
--  * clean_name(narration): the payee as a person reads it ("CAS*SWIGGY 4021" -> "SWIGGY",
--    "Categorised: Splitwise: Blinkit" -> "Blinkit"). History shows it and searches it beside the
--    stored narration. It is a function, not a column, because journal entries never change.
--  * card_event: what the member did with each card (shown, tapped, chip chosen, dismissed,
--    snoozed, hidden, "not useful", replied) and how long they took. The phone queues events and
--    sends them with its usual sync. Nothing reads them yet: it is the data a later ranker learns
--    from.
--  * card_state: a snooze (until a time) or a hide, kept on the server so it holds on every phone
--    and home leaves those cards out.

BEGIN;

CREATE OR REPLACE FUNCTION clean_name(n TEXT) RETURNS TEXT LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  WITH a AS (SELECT regexp_replace(coalesce(n, ''), '^\s*((categorised|splitwise)\s*:\s*)+', '', 'i') AS s),
  b AS (SELECT regexp_replace(s, '^\s*((upi|pos|vps|imps|neft|rtgs|ach|nach|mmt|bil|onl|ecom|ach d|nach dr)[\s/:*\-]+)+', '', 'i') AS s FROM a),
  c AS (SELECT regexp_replace(s, '^[A-Za-z]{2,6}\s?\*\s*', '') AS s FROM b),
  d AS (SELECT regexp_replace(s, '[/|_*]+', ' ', 'g') AS s FROM c),
  e AS (SELECT regexp_replace(s, '\s+(ref|txn|utr|rrn)\b.*$', '', 'i') AS s FROM d),
  f AS (SELECT regexp_replace(s, '[\s\-:]*[0-9Xx]{5,}.*$', '') AS s FROM e),
  g AS (SELECT btrim(regexp_replace(s, '\s+', ' ', 'g')) AS s FROM f)
  SELECT CASE
    WHEN lower(s) ~ 'bundl ?technologies|swiggy' THEN 'Swiggy'
    WHEN lower(s) ~ 'zomato' THEN 'Zomato'
    WHEN lower(s) ~ 'grofers|blinkit' THEN 'Blinkit'
    WHEN lower(s) ~ 'kiranakart|zepto' THEN 'Zepto'
    WHEN lower(s) ~ 'ani ?technologies|olacabs' THEN 'Ola'
    WHEN lower(s) ~ '^uber' THEN 'Uber'
    WHEN lower(s) ~ 'avenue ?supermarts|dmart' THEN 'DMart'
    WHEN lower(s) ~ 'innovative ?retail|bigbasket' THEN 'BigBasket'
    WHEN s = '' THEN btrim(coalesce(n, ''))
    ELSE s END
  FROM g
$$;

CREATE TABLE IF NOT EXISTS card_event (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  card_id       TEXT NOT NULL,
  card_kind     TEXT NOT NULL DEFAULT '',
  event         TEXT NOT NULL CHECK (event IN ('shown','tap','chip','dismiss','snooze','hide','not_useful','reply')),
  detail        TEXT,                    -- the chip's label or the action's label
  until_at      TIMESTAMPTZ,             -- a snooze's end
  ms_to_act     BIGINT,                  -- from first shown to this event
  at            TIMESTAMPTZ NOT NULL,    -- when it happened on the phone
  client_id     TEXT NOT NULL,           -- the phone's id, so a resend is kept once
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (member_id, client_id)
);
CREATE INDEX IF NOT EXISTS card_event_kind_idx ON card_event (household_id, card_kind, event);
ALTER TABLE card_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY card_event_own ON card_event
  USING (household_id = app_household() AND member_id = app_member())
  WITH CHECK (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT ON card_event TO money_app;
GRANT USAGE ON SEQUENCE card_event_id_seq TO money_app;

CREATE TABLE IF NOT EXISTS card_state (
  member_id      BIGINT NOT NULL REFERENCES member(id),
  household_id   BIGINT NOT NULL REFERENCES household(id),
  card_id        TEXT NOT NULL,
  snoozed_until  TIMESTAMPTZ,
  hidden_at      TIMESTAMPTZ,
  updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (member_id, card_id)
);
ALTER TABLE card_state ENABLE ROW LEVEL SECURITY;
CREATE POLICY card_state_own ON card_state
  USING (household_id = app_household() AND member_id = app_member())
  WITH CHECK (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT, UPDATE, DELETE ON card_state TO money_app;

-- History folds entries by raw event and Splitwise link; both lookups need these.
CREATE INDEX IF NOT EXISTS journal_entry_raw_event_idx ON journal_entry (raw_event_id) WHERE raw_event_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS splitwise_link_raw_event_idx ON splitwise_link (raw_event_id) WHERE raw_event_id IS NOT NULL;

COMMIT;
