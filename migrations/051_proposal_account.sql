-- 051_proposal_account.sql: a captured payment always lands on a registry account.
--
-- A message naming an account the registry doesn't have (by its last 4 digits) registers it from the
-- message, and a payment that names no account goes to the member's "Unknown" suspense account, so
-- an answer is never refused for want of an account (capture/registry.go). The proposal keeps the
-- account the message named, so an answer to a proposal captured before can still find or register it.

BEGIN;

ALTER TABLE txn_proposal
  ADD COLUMN account_last4 TEXT CHECK (account_last4 ~ '^[0-9]{4}$'),
  ADD COLUMN account_kind  TEXT CHECK (account_kind IN ('bank','card','upi','wallet'));

-- Proposals captured without a reference kept the digits in their dedupe key ("C|?1234|...").
UPDATE txn_proposal SET account_last4 = substring(dedupe_key FROM '^C\|\?([0-9]{4})\|')
 WHERE registry_id IS NULL AND dedupe_key ~ '^C\|\?[0-9]{4}\|';

COMMIT;
