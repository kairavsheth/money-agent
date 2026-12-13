-- 114_emergency_info.sql: the household's emergency information (package L1).
--
-- What exists and where it is, for the day someone else has to deal with it: bank accounts, cards,
-- demat and loan accounts, insurance policies, FDs, lockers, property papers, and whom to call, each
-- with its nominee and where the papers are kept. Open to every member, with no gated access, for
-- transparency within the family (owner, 2026-12-07).
--
-- Found from sources first: package emergency lists every account in the registry, every insurance
-- policy and FD among the deadlines, and every insurer seen on a medical claim (source_ref keeps one
-- row each; what members wrote is never overwritten). Members add the rest. Never a balance, a full
-- account number or a password: only last digits, as everywhere else.

BEGIN;

CREATE TABLE emergency_item (
  id                BIGSERIAL PRIMARY KEY,
  household_id      BIGINT NOT NULL REFERENCES household(id),
  kind              TEXT NOT NULL CHECK (kind IN ('account','card','investment','policy','loan','locker','property','document','contact','note')),
  title             TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 120),
  institution       TEXT NOT NULL DEFAULT '',
  ref_hint          TEXT CHECK (ref_hint ~ '^[0-9A-Za-z]{1,6}$'),  -- last digits only, never a full number
  holder_member_id  BIGINT REFERENCES member(id),
  nominee           TEXT NOT NULL DEFAULT '',          -- as the holder said it ("Mom", "Kairav and Riya 50/50")
  nominee_status    TEXT NOT NULL DEFAULT 'unknown' CHECK (nominee_status IN ('unknown','set','none','not_sure')),
  kept_where        TEXT NOT NULL DEFAULT '',          -- where the papers, card or key are
  contact           TEXT NOT NULL DEFAULT '',          -- whom to call: branch, agent, relationship manager
  notes             TEXT NOT NULL DEFAULT '',
  source_ref        TEXT,                              -- 'registry:<id>', 'deadline:<id>', 'insurer:<name>' when found; NULL when added
  hidden            BOOLEAN NOT NULL DEFAULT false,    -- closed, or not the household's
  updated_by        BIGINT REFERENCES member(id),
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, source_ref)
);

ALTER TABLE emergency_item ENABLE ROW LEVEL SECURITY;
CREATE POLICY emergency_item_household ON emergency_item FOR SELECT USING (household_id = app_household());
GRANT SELECT ON emergency_item TO money_app;

COMMIT;
