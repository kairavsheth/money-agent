-- 119_shared_payments.sql: a payment one member made can be shown to another, who adds context.
--
-- Kairav (2026-12-07): "I may need Dad to approve or add context for a txn if I paid on his behalf",
-- and "I may use my card on Dad's Amazon account, so the bill reaches him but the payment alert
-- comes to me". Delegation is per payment, never for a period.
--
-- A share is a nudge row on the payment's proposal for the other member, so every check that
-- already lets "whoever was asked" read and answer a card (capture.Apply, the API's canSee) covers it:
--  * kind 'asked': a member asked them about it ("Ask Dad"). Pending until they answer.
--  * kind 'context': a message about the payment reached their phone or mailbox (the order email in
--    Dad's inbox, the same alert on both phones). Pending (a card) when an order or invoice is in their
--    mailbox and the payment is not filed yet; otherwise status 'shared': they see it and can add
--    context, and nothing is asked.
-- One share per member per payment; asking again re-opens it.
--
-- txn_proposal's row-level security was payer-only; a member now also sees a proposal they hold a
-- nudge on (read only: writes stay with the owner role after the API's checks). Its raw event and
-- evidence messages (redacted) come with it: Kairav approved members seeing each other's redacted
-- messages for a shared payment (2026-12-07).

BEGIN;

ALTER TABLE nudge DROP CONSTRAINT nudge_status_check;
ALTER TABLE nudge ADD CONSTRAINT nudge_status_check
  CHECK (status IN ('pending','answered','digested','expired','shared'));
CREATE UNIQUE INDEX nudge_share_idx ON nudge (proposal_id, member_id) WHERE kind IN ('asked','context');
CREATE INDEX nudge_proposal_member_idx ON nudge (proposal_id, member_id);

CREATE POLICY txn_proposal_shared ON txn_proposal FOR SELECT USING (
  household_id = app_household()
  AND EXISTS (SELECT 1 FROM nudge n WHERE n.proposal_id = txn_proposal.id AND n.member_id = app_member()));

-- The messages behind a payment the member can see (its own, and its evidence).
CREATE POLICY raw_event_shared ON raw_event FOR SELECT USING (
  household_id = app_household()
  AND (EXISTS (SELECT 1 FROM txn_proposal p WHERE p.raw_event_id = raw_event.id)
       OR EXISTS (SELECT 1 FROM proposal_evidence pe WHERE pe.raw_event_id = raw_event.id)));

-- 'order': an order, invoice, booking or bill email that names the payment (package orders).
ALTER TABLE proposal_evidence DROP CONSTRAINT proposal_evidence_kind_check;
ALTER TABLE proposal_evidence ADD CONSTRAINT proposal_evidence_kind_check
  CHECK (kind IN ('investment_confirmation','refund_notice','other','repeat','order'));

-- Evidence from another member's phone or mailbox shares the payment with them. A trigger, so every
-- path that files evidence (capture, seeds, orders, and later ones) does it.
CREATE FUNCTION share_from_evidence() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
SET search_path = public AS $$
DECLARE
  payer  BIGINT;
  st     TEXT;
  other  BIGINT;
BEGIN
  SELECT member_id, status INTO payer, st FROM txn_proposal WHERE id = NEW.proposal_id;
  SELECT member_id INTO other FROM raw_event WHERE id = NEW.raw_event_id;
  IF payer IS NULL OR other IS NULL OR other = payer THEN
    RETURN NEW;
  END IF;
  INSERT INTO nudge (household_id, member_id, kind, proposal_id, payload, status)
  VALUES (NEW.household_id, other, 'context', NEW.proposal_id,
          jsonb_build_object('why', NEW.kind, 'raw_event_id', NEW.raw_event_id, 'payer_member_id', payer),
          CASE WHEN NEW.kind = 'order' AND st = 'pending' THEN 'pending' ELSE 'shared' END)
  ON CONFLICT (proposal_id, member_id) WHERE kind IN ('asked','context') DO NOTHING;
  RETURN NEW;
END $$;

CREATE TRIGGER proposal_evidence_share AFTER INSERT ON proposal_evidence
  FOR EACH ROW EXECUTE FUNCTION share_from_evidence();

-- Inbox kind: the member someone asked about a payment answered ("Dad filed it as Shopping").
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['shared_answer'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
