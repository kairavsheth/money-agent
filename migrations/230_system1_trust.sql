-- System 1 stage C: how often System 1's sure answer for each slot (category, for, split, plan) was
-- what the member filed. A slot is filled without asking only once enough sure answers were right.
CREATE TABLE IF NOT EXISTS s1_trust (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  slot          TEXT NOT NULL,
  n             INT NOT NULL,              -- sure answers checked (the latest ones)
  right_n       INT NOT NULL,              -- of those, what the member filed
  computed_at   TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (household_id, slot)
);

-- The decision log also keeps the filed category's name, so a sure answer (which names categories)
-- can be checked against it.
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
        'category', NEW.category_account_id,
        'category_name', (SELECT a.name FROM account a WHERE a.id = NEW.category_account_id),
        'spent_for', NEW.spent_for, 'spent_for_member_id', NEW.spent_for_member_id,
        'split_group_id', NEW.split_group_id, 'split_with', to_jsonb(NEW.split_with), 'context_id', NEW.context_id,
        'direction', NEW.direction, 'status', NEW.status),
      outcome_at = COALESCE(NEW.decided_at, now())
    WHERE d.id = (SELECT max(x.id) FROM s1_decision x WHERE x.household_id = NEW.household_id AND x.subject = 'proposal:' || NEW.id);
  END IF;
  RETURN NULL;
END $$;

-- Outcomes filed before this kept only the category id: add its name.
UPDATE s1_decision d SET outcome = d.outcome || jsonb_build_object('category_name', a.name)
FROM account a WHERE d.outcome IS NOT NULL AND NOT d.outcome ? 'category_name' AND a.id = (d.outcome->>'category')::bigint;
