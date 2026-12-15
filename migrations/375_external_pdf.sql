-- external_item kind pdf_tables (Kairav 2026-12-15): while a backfill run's processing is external,
-- a statement or contract note that docling would read is read by the backfill processor instead.
--   pdf_tables   subject 'email_att:<id>'      the attachment stays pending until the answer comes;
--                                               the next /tick parses the answer like docling's output
ALTER TABLE external_item DROP CONSTRAINT IF EXISTS external_item_kind_check;
ALTER TABLE external_item ADD CONSTRAINT external_item_kind_check
  CHECK (kind IN ('sms_parse','email_triage','s1_decide','pdf_tables'));
