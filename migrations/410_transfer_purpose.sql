-- 410_transfer_purpose.sql: more answers for money moved between two members (Kairav 2026-12-16:
-- "transfers from dad to me can be gifts, pocket money, loans, a lot of other things").
--
-- purpose is what the member said it was; counts stays what it means for who owes whom:
--   owed     loan, paying_back            the receiver owes the sender (or is owed that much less)
--   support  pocket_money, gift, support  given, nobody pays it back (listed as support given)
--   family   family                       money to run the house: the sender funded the family pool
--                                         and the receiver holds it, so the pool owes the sender and
--                                         the receiver owes the pool until spent on the family
--   none     own_money, other             counts nowhere (their own money handed over; anything
--                                         else, with the member's words in counts_note)
-- Answers given before this migration keep purpose NULL ('owed' = loan or paying back) except
-- 'support', which is support.

BEGIN;

ALTER TABLE household_transfer DROP CONSTRAINT IF EXISTS household_transfer_counts_check;
ALTER TABLE household_transfer ADD CONSTRAINT household_transfer_counts_check
  CHECK (counts IN ('owed','support','family','none'));
ALTER TABLE household_transfer ADD COLUMN purpose TEXT CHECK (purpose IN
  ('loan','paying_back','pocket_money','gift','support','family','own_money','other'));
ALTER TABLE household_transfer ADD COLUMN counts_note TEXT;
UPDATE household_transfer SET purpose = 'support' WHERE counts = 'support';

COMMIT;
