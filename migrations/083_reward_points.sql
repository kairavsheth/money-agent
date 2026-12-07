-- 083_reward_points.sql: C4 card reward points (balance, and points about to expire) read from the
-- bank's SMS and emails, and the inbox kind that warns before they lapse.

BEGIN;

CREATE TABLE reward_points (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  member_id        BIGINT REFERENCES member(id),
  registry_id      BIGINT REFERENCES account_registry(id),
  institution      TEXT NOT NULL DEFAULT '',
  last4            TEXT CHECK (last4 ~ '^[0-9]{4}$'),
  balance_points   BIGINT CHECK (balance_points >= 0),
  expiring_points  BIGINT CHECK (expiring_points >= 0),
  expires_on       DATE,
  source           TEXT NOT NULL CHECK (source IN ('sms','notification','email')),
  raw_event_id     BIGINT NOT NULL UNIQUE REFERENCES raw_event(id),
  stated_at        TIMESTAMPTZ NOT NULL,                       -- when the message arrived
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (num_nonnulls(balance_points, expiring_points) >= 1)
);
CREATE INDEX reward_points_card_idx ON reward_points (household_id, institution, last4, stated_at);

ALTER TABLE reward_points ENABLE ROW LEVEL SECURITY;
CREATE POLICY reward_points_visible ON reward_points FOR SELECT USING (household_id = app_household() AND (
  member_id = app_member() OR (registry_id IS NOT NULL AND can_see_registry(registry_id))));
GRANT SELECT ON reward_points TO money_app;

-- Inbox kind: card reward points expiring within 30 days (and again within 7).
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['reward_points_expiring'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
