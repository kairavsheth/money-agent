-- 505_email_sent_to.sql: the address each mail was sent to (the member's alias when one decided
-- whose it is), so statement and password cards can say which address a mail came to (Kairav
-- 2026-12-17). New mail gets it from the Gmail sync; stored mail is filled from its raw copy, a
-- batch per mailbox per sync.
ALTER TABLE email_message ADD COLUMN IF NOT EXISTS sent_to TEXT;
