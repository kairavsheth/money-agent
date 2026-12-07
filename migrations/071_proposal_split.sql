-- Who a shared payment was split with, as the member said it on the card ("split with Rohan").
-- Kept as names, not only in the note, so the Splitwise expense that arrives later can be matched
-- to it.
ALTER TABLE txn_proposal ADD COLUMN IF NOT EXISTS split_with TEXT[]
  CHECK (split_with IS NULL OR cardinality(split_with) <= 10);
