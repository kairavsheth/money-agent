-- 151_split_shares.sql: an uneven split (Kairav, 2026-12-08: a split isn't always even, and in a
-- group not everyone may be in it). Name → paise for each person in the split; the payer's own
-- share is under "me". NULL: split evenly.
ALTER TABLE txn_proposal ADD COLUMN IF NOT EXISTS split_shares JSONB
  CHECK (split_shares IS NULL OR jsonb_typeof(split_shares) = 'object');
