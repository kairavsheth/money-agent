-- 040_context_generic.sql: a context is any budgeted context (a trip, an event such as a wedding or a
-- party, a project or renovation, or anything else), not only a trip.
--  * kind 'other' for a context that is none of the named kinds
--  * match_terms: vendor or payee words a member sets ("tiles", "contractor"); a debit in the window
--    whose narration or payee names one is tagged
--  * category_account_ids: categories a member links (Expenses:Home:Repairs for a renovation); a debit
--    in the window in one of them is asked about

BEGIN;

ALTER TABLE context DROP CONSTRAINT context_kind_check;
ALTER TABLE context ADD CONSTRAINT context_kind_check CHECK (kind IN ('trip','event','club','project','other'));

ALTER TABLE context
  ADD COLUMN match_terms          TEXT[]   NOT NULL DEFAULT '{}',
  ADD COLUMN category_account_ids BIGINT[] NOT NULL DEFAULT '{}';

COMMIT;
