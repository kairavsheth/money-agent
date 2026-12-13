-- 270_one_reader_source_health.sql: one classifier pass over raw_event, and what the phone says
-- about itself kept for the sources-health screen.
--
-- Package classify reads each new SMS, notification and email once (raw_event_scan is its cursor)
-- and hands card statements and points to cardstmt, bills and deadlines to found, and 'other' mail to
-- orders. It replaces card_notice_cursor, found_scan's message cursor and orders' NOT EXISTS scan.
-- The cursor starts where the slowest of them stood, so nothing unread is skipped; every reader
-- keeps by raw_event_id, so a message read twice adds nothing.
--
-- member_device keeps the last heartbeat's app version, SMS permission and notification access
-- (the phone has always sent them; only a sync_error item was kept) so GET /sources/health can say
-- which phone stopped reading and why.

BEGIN;

CREATE TABLE raw_event_scan (
  household_id       BIGINT PRIMARY KEY REFERENCES household(id),
  last_raw_event_id  BIGINT NOT NULL DEFAULT 0,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE raw_event_scan ENABLE ROW LEVEL SECURITY;

INSERT INTO raw_event_scan (household_id, last_raw_event_id)
SELECT h.id, LEAST(
    COALESCE((SELECT c.last_raw_event_id FROM card_notice_cursor c WHERE c.household_id = h.id), 0),
    COALESCE((SELECT f.last_raw_event_id FROM found_scan f WHERE f.household_id = h.id), 0),
    COALESCE((SELECT min(m.raw_event_id) - 1 FROM email_message m WHERE m.household_id = h.id AND m.kind = 'other'
      AND NOT EXISTS (SELECT 1 FROM order_email o WHERE o.raw_event_id = m.raw_event_id)), 9223372036854775807))
FROM household h;

DROP TABLE card_notice_cursor;
ALTER TABLE found_scan DROP COLUMN last_raw_event_id;

ALTER TABLE member_device
  ADD COLUMN app_version       TEXT,
  ADD COLUMN sms_permission    BOOLEAN,
  ADD COLUMN listener_enabled  BOOLEAN;

COMMIT;
