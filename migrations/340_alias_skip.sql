-- An alias the household doesn't want read (Kairav 2026-12-15): mail addressed to it is skipped at
-- triage, never fetched or stored. Such an alias names no member.
ALTER TABLE gmail_alias ADD COLUMN skip BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE gmail_alias ALTER COLUMN member_id DROP NOT NULL;
ALTER TABLE gmail_alias ADD CONSTRAINT gmail_alias_member_or_skip CHECK (skip OR member_id IS NOT NULL);

-- Aliases changed: the next read of the mailbox moves its stored mail to whoever the aliases now
-- say it is for (and drops what now goes to an alias not read), then clears the flag.
ALTER TABLE gmail_connection ADD COLUMN reattribute BOOLEAN NOT NULL DEFAULT false;
