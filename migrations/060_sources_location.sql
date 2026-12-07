-- 060_sources_location.sql: where a transaction came from, and where it happened.
--
--  * proposal_source: every further message that reported a proposal's payment (the bank's SMS and
--    the UPI app's notification, the same alert on two phones, the emailed alert) is kept against the
--    proposal it repeated, so a transaction can show all its sources (GET /txn/{id}/sources).
--  * location_sample: the phone's coarse location fixes (with permission). Raw coordinates are kept
--    30 days (tick purges them), each fix is clustered into a household place that keeps only a
--    rounded centre, area and city.
--  * txn_proposal.place_from: how its place was found: 'capture' (the phone's fix when the alert
--    arrived) or 'nearby' (a fix of the paying member's phone within minutes of the payment).

BEGIN;

CREATE TABLE proposal_source (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  proposal_id   BIGINT NOT NULL REFERENCES txn_proposal(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX proposal_source_proposal_idx ON proposal_source (proposal_id);
ALTER TABLE proposal_source ENABLE ROW LEVEL SECURITY;
CREATE POLICY proposal_source_household ON proposal_source USING (household_id = app_household());
GRANT SELECT ON proposal_source TO money_app;

ALTER TABLE place
  ADD COLUMN area     TEXT,                               -- neighbourhood, from the phone's geocoder
  ADD COLUMN country  TEXT;

ALTER TABLE txn_proposal
  ADD COLUMN place_from TEXT CHECK (place_from IN ('capture','nearby'));
UPDATE txn_proposal SET place_from = 'capture' WHERE place_id IS NOT NULL;

CREATE TABLE location_sample (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  device_id     BIGINT NOT NULL REFERENCES member_device(id),
  at            TIMESTAMPTZ NOT NULL,
  lat           NUMERIC(8,5) NOT NULL CHECK (lat BETWEEN -90 AND 90),
  lon           NUMERIC(8,5) NOT NULL CHECK (lon BETWEEN -180 AND 180),
  accuracy_m    INT,
  place_id      BIGINT REFERENCES place(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (device_id, at)
);
CREATE INDEX location_sample_member_at_idx ON location_sample (member_id, at);
ALTER TABLE location_sample ENABLE ROW LEVEL SECURITY;
CREATE POLICY location_sample_own ON location_sample USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON location_sample TO money_app;

COMMIT;
