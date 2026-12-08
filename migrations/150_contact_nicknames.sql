-- 150_contact_nicknames.sql: nicknames from the phone's contacts, so "split with Ronnie" finds Rohan
-- (Kairav, 2026-12-08: import every contact, look people up by name or nickname).
ALTER TABLE contact ADD COLUMN IF NOT EXISTS nicknames TEXT[] NOT NULL DEFAULT '{}';
