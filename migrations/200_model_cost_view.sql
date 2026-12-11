-- What the models cost, per month, task and member (Kairav, 2026-12-10: no budget cap for now, but
-- keep logging cost per task and member). model_call has no member: an agent call's subject names
-- its run ('agent_run:<id>'), whose member is on agent_run; email calls name the mailbox's message
-- ('email:<id>'). Everything else is the household's own work (SMS parsing, triage, shadow calls).
-- Read by the owner from the database; the app role doesn't get it.

BEGIN;

CREATE OR REPLACE VIEW model_cost AS
SELECT c.household_id,
       date_trunc('month', c.at AT TIME ZONE 'Asia/Kolkata')::date AS month,
       c.task_id,
       r.member_id,
       m.display_name AS member,
       count(*) AS calls,
       sum(c.tokens_in)::bigint AS tokens_in,
       sum(c.tokens_out)::bigint AS tokens_out,
       sum(c.cost_nanousd)::bigint AS cost_nanousd,
       round(sum(c.cost_nanousd) / 1e9, 4) AS cost_usd
FROM model_call c
LEFT JOIN agent_run r ON r.id = CASE WHEN c.subject ~ '^agent_run:[0-9]+$' THEN substring(c.subject FROM 11)::bigint END
LEFT JOIN member m ON m.id = r.member_id
GROUP BY 1, 2, 3, 4, 5;

REVOKE ALL ON model_cost FROM PUBLIC;

COMMIT;
