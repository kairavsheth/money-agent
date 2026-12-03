-- 031_tax_predicates.sql: DRAFT tier-2 predicates for the categories schema.sql seeds (listed
-- equity shares and equity-oriented fund units), so the owner can review and activate a complete
-- set for those once real source text is attached. Like the seeds in schema.sql these are drafts
-- with no source quote: they cannot be activated until the text is attached (activate_rule_version
-- refuses), and anything outside these categories classifies to null, which blocks the disposal
-- instead of guessing. Other categories come through the rule-update workflow from primary sources.
--
-- Facts vocabulary (instrument.asset_class) used by the importers: 'equity_share' (INE... shares),
-- 'equity_mf' (equity-oriented fund units and equity ETFs). Other classes ('debt_mf', 'gold_etf',
-- 'international_fof', ...) are set by the owner when confirming an instrument's facts.

BEGIN;

INSERT INTO rule_version (rule_key, value, effective, extracted_by, source_id) VALUES
 ('cg.classify',
  '{"jsonlogic":{"if":[{"==":[{"var":"asset_class"},"equity_share"]},"equity_share",{"==":[{"var":"asset_class"},"equity_mf"]},"equity_oriented_fund_unit",null]}}',
  daterange('2018-04-01', NULL, '[)'), 'seed', 1),
 -- Neither seeded category is ever deemed short-term; the specified-mutual-fund rule belongs to
 -- debt funds, which cg.classify above does not classify yet.
 ('cg.deemed_short_term', '{"jsonlogic":{"!":[true]}}', daterange('2018-04-01', NULL, '[)'), 'seed', 1);

-- Equity-oriented fund units bought from the fund house are not listed, but section 112A and the
-- STT-based rates apply to them all the same. These drafts repeat schema.sql's seeds with the same
-- treatment for "unlisted" units, for the owner to activate instead of the listed-only seeds.
INSERT INTO rule_version (rule_key, value, effective, extracted_by, source_id) VALUES
 ('cg.rate.equity_oriented_fund_unit',
  '{"listed":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"indexation":false,"exemption":true}},"unlisted":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"indexation":false,"exemption":true}}}',
  daterange('2018-04-01','2024-07-23','[)'), 'seed', 1),
 ('cg.rate.equity_oriented_fund_unit',
  '{"listed":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"indexation":false,"exemption":true}},"unlisted":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"indexation":false,"exemption":true}}}',
  daterange('2024-07-23', NULL, '[)'), 'seed', 1);

COMMIT;
