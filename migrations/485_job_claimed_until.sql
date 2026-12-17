-- A job being run holds claimed_until (now + lease) until it finishes, so the tick and the admin
-- "run now" hook (POST /admin/jobs/{kind}/run) never run the same job at the same time. The tick
-- used to rely only on next_run_at, which the hook could not read as "running".
ALTER TABLE job ADD COLUMN IF NOT EXISTS claimed_until TIMESTAMPTZ;
