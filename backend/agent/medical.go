package agent

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/medical"
	"github.com/kairavsheth/money-agent/backend/router"
)

// Medical bills, health-insurance claims and emergency information (package L1), without a model.
// backend/medical finds claims in insurer and TPA messages and asks about larger hospital payments;
// here they become cards for the member who paid or whose phone or mailbox got the message, and
// found accounts and policies with no nominee noted are asked about to their holder. Taps are
// handled here; words on a claim card go to the model (tools medical_claims, emergency_info), and
// words on a nominee card are the nominee.

// Card flag kinds and options.
const (
	KindMedicalBill     = "medical_bill"
	KindMedicalToFile   = "medical_to_file"
	KindMedicalQuery    = "medical_query"
	KindMedicalRejected = "medical_rejected"
	KindEmergencyNom    = "emergency_nominee"

	MedClaimIt   = "I'll claim it"
	MedCashless  = "Cashless, covered"
	MedNoClaim   = "Not claiming"
	MedFiled     = "Filed it"
	MedSent      = "Sent them"
	MedNoted     = "Got it"
	NomNone      = "No nominee yet"
	NomNotSure   = "Not sure"
	toFileNudge  = 7 // days after "I'll claim it" before asking whether it was filed
	nomineeAfter = 3 // days a found item waits before its nominee is asked about
)

// MedicalReview counts one review pass.
type MedicalReview struct {
	Cards int `json:"cards"`
}

// ReviewMedical posts claim and nominee cards. /tick runs it with the obligations pass; each card's
// key keeps it from being posted twice.
func ReviewMedical(ctx context.Context, sys *pgxpool.Pool, hh int64, now time.Time) (MedicalReview, error) {
	var res MedicalReview
	var list []medical.Claim
	err := db.InTx(ctx, sys, func(tx pgx.Tx) (err error) { list, err = medical.Claims(ctx, tx, hh); return })
	if err != nil {
		return res, err
	}
	n := now.In(IST)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)
	post := func(member int64, key, kind, title, body string, opts []string, flag Flag, entries []int64) error {
		isNew, err := inbox.Open(ctx, sys, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: KindQuestion,
			DedupeKey: fmt.Sprintf("agent:%d:%s", member, key), Title: title,
			Payload: struct {
				CardPayload
				Flag Flag `json:"flag"`
			}{CardPayload{Body: body, EntryIDs: entries, Options: opts, Key: key}, flag}})
		if isNew {
			res.Cards++
		}
		return err
	}
	for _, c := range list {
		if c.MemberID == nil {
			continue
		}
		entries := []int64{}
		if c.EntryID != nil {
			entries = []int64{*c.EntryID}
		}
		flag := Flag{EntryIDs: entries, ClaimID: c.ID}
		where := claimWhere(c)
		var err error
		switch c.Status {
		case medical.Asked:
			flag.Kind = KindMedicalBill
			body := fmt.Sprintf("You paid %s on %s. If you have health insurance, a reimbursement claim usually has to reach the insurer within 15 to 30 days of discharge.",
				Rupees(derefOr(c.BillPaise)), c.TreatedOn.Format("2 Jan"))
			err = post(*c.MemberID, fmt.Sprintf("medical_bill:%d", c.ID), flag.Kind,
				fmt.Sprintf("Claim %s%s from insurance?", Rupees(derefOr(c.BillPaise)), where), body,
				[]string{MedClaimIt, MedCashless, MedNoClaim}, flag, entries)
		case medical.ToFile:
			if c.StatusOn == nil || today.Sub(*c.StatusOn) < toFileNudge*24*time.Hour {
				continue
			}
			flag.Kind = KindMedicalToFile
			err = post(*c.MemberID, fmt.Sprintf("medical_to_file:%d", c.ID), flag.Kind, "Filed the claim"+where+"?",
				fmt.Sprintf("You said you'd claim the %s bill. I haven't seen the insurer acknowledge it yet; claims filed late can be refused.",
					Rupees(derefOr(c.BillPaise))), []string{MedFiled, MedNoClaim}, flag, entries)
		case medical.Query:
			flag.Kind = KindMedicalQuery
			err = post(*c.MemberID, fmt.Sprintf("medical_query:%d:%s", c.ID, isoDay(c.StatusOn)), flag.Kind,
				fmt.Sprintf("%s needs documents for claim %s", orInsurer(c.Insurer), c.ClaimRef),
				"The claim is on hold until they get them; check their email or SMS for the list. Tell me when you've sent them.",
				[]string{MedSent}, flag, entries)
		case medical.Rejected:
			if c.StatusOn != nil && today.Sub(*c.StatusOn) > 30*24*time.Hour {
				continue
			}
			flag.Kind = KindMedicalRejected
			body := "They said no. The letter says why; you can ask them to review it, or take it to the insurer's grievance cell and then the Insurance Ombudsman."
			err = post(*c.MemberID, fmt.Sprintf("medical_rejected:%d", c.ID), flag.Kind,
				fmt.Sprintf("%s turned down claim %s", orInsurer(c.Insurer), c.ClaimRef), body, []string{MedNoted}, flag, entries)
		}
		if err != nil {
			return res, err
		}
	}
	// Nominees: one open question per holder at a time, for found accounts and policies.
	rows, err := sys.Query(ctx, `SELECT DISTINCT ON (e.holder_member_id) e.id, e.holder_member_id, e.title, coalesce(e.ref_hint, ''), e.kind
		FROM emergency_item e WHERE e.household_id = $1 AND NOT e.hidden AND e.source_ref IS NOT NULL AND e.holder_member_id IS NOT NULL
		  AND e.kind IN ('account','investment','policy') AND e.nominee_status = 'unknown' AND e.created_at < $2
		  AND NOT EXISTS (SELECT 1 FROM inbox_item i WHERE i.household_id = e.household_id AND i.member_id = e.holder_member_id
		    AND i.payload->'flag'->>'kind' = 'emergency_nominee' AND (i.status = 'open' OR i.payload->'flag'->>'item_id' = e.id::text))
		ORDER BY e.holder_member_id, e.kind, e.id`, hh, now.Add(-nomineeAfter*24*time.Hour))
	if err != nil {
		return res, err
	}
	type nom struct {
		id, holder       int64
		title, ref, kind string
	}
	noms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nom, error) {
		var x nom
		return x, r.Scan(&x.id, &x.holder, &x.title, &x.ref, &x.kind)
	})
	if err != nil {
		return res, err
	}
	for _, x := range noms {
		what := x.title
		if x.ref != "" {
			what += " ••" + x.ref
		}
		if err := post(x.holder, fmt.Sprintf("emergency_nominee:%d", x.id), KindEmergencyNom, "Who's the nominee on "+what+"?",
			"For the family's emergency list, which everyone in the household can see. Type the name (or names and shares); "+
				"you can add where the papers are on the Family info page.",
			[]string{NomNone, NomNotSure}, Flag{Kind: KindEmergencyNom, ItemID: x.id}, []int64{}); err != nil {
			return res, err
		}
	}
	return res, nil
}

func claimWhere(c medical.Claim) string {
	if c.Hospital != "" {
		return " at " + c.Hospital
	}
	if c.Insurer != "" {
		return " with " + c.Insurer
	}
	return ""
}

func orInsurer(s string) string {
	if s == "" {
		return "The insurer"
	}
	return s
}

func isoDay(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// answerMedical handles a tap on a claim or nominee card. ok is false when the words aren't the
// card's (they go to the model), except on a nominee card, where words are the nominee.
func (a *Agent) answerMedical(ctx context.Context, hh, member, itemID int64, card flagCard, said string) (Answer, bool, error) {
	f := *card.Flag
	now := a.now()
	var done string
	err := db.InTx(ctx, a.Sys, func(tx pgx.Tx) error {
		set := func(status string) error {
			_, err := medical.UpdateClaim(ctx, tx, hh, member, f.ClaimID, medical.ClaimInput{Status: &status}, now)
			return err
		}
		bill := func(answer string) error {
			_, err := medical.AnswerBill(ctx, tx, hh, f.ClaimID, answer, now)
			return err
		}
		switch {
		case f.Kind == KindMedicalBill && said == MedClaimIt:
			done = "Noted. I'll watch for the insurer's messages and track the money owed once it's filed."
			return bill(medical.AnswerClaim)
		case f.Kind == KindMedicalBill && said == MedCashless:
			done = "OK, the insurer paid the hospital; this was your part."
			return bill(medical.AnswerCashless)
		case (f.Kind == KindMedicalBill || f.Kind == KindMedicalToFile) && said == MedNoClaim:
			done = "OK, not claiming it."
			if f.Kind == KindMedicalBill {
				return bill(medical.AnswerNo)
			}
			return set(medical.Dropped)
		case f.Kind == KindMedicalToFile && said == MedFiled:
			done = "Good. I'll follow the claim from the insurer's messages."
			return set(medical.Filed)
		case f.Kind == KindMedicalQuery && said == MedSent:
			done = "Good. I'll watch for the decision."
			return set(medical.Filed)
		case f.Kind == KindMedicalRejected && said == MedNoted:
			done = "OK."
			return nil
		case f.Kind == KindEmergencyNom:
			in := medical.ItemInput{}
			switch said {
			case NomNone:
				s := "none"
				in.NomineeStatus = &s
				done = "Noted: no nominee yet. Adding one at the bank or insurer saves the family a lot of paperwork."
			case NomNotSure:
				s := "not_sure"
				in.NomineeStatus = &s
				done = "OK. The bank's app or a passbook usually shows it."
			default:
				name := strings.TrimSpace(said)
				if len(name) > 300 {
					name = name[:300]
				}
				in.Nominee = &name
				done = "Saved to the family's emergency list."
			}
			_, err := medical.UpdateItem(ctx, tx, hh, member, f.ItemID, in)
			return err
		}
		return errNotOption
	})
	if err == errNotOption {
		return Answer{}, false, nil
	}
	if err != nil {
		return Answer{}, true, err
	}
	return Answer{Answer: done, EntryIDs: []int64{}, Done: done}, true, a.closeCard(ctx, itemID, card.Thread, said, done)
}

var medicalTools = []router.Tool{
	{Name: "medical_claims", Description: "The household's medical bills and health-insurance claims (open to every member): " +
		"insurer or TPA, claim number, patient, hospital, cashless or reimbursement, status (asked: a hospital payment not yet " +
		"answered; to_file, filed, query: documents asked for, approved, settled, rejected), the bill, claimed, approved and " +
		"settled amounts, what is still owed by the insurer and by when, and the payment (entry_id). Found from insurer and TPA " +
		"SMS and mail and from hospital payments. For \"has my claim come\", \"how much is the insurer paying\", \"what's pending\".",
		Schema: noArgs()},
	{Name: "emergency_info", Description: "The household's emergency list, open to every member: bank accounts, cards, demat " +
		"and loan accounts, insurance policies, FDs, lockers, property papers and whom to call, each with its holder, last " +
		"digits, nominee (or none / not sure), where the papers are kept and notes. Never balances. For \"who is the nominee " +
		"on\", \"where are the papers for\", \"what policies do we have\".", Schema: noArgs()},
}

// medicalClaims is medical_claims, under the member's row-level security (the household's rows).
func (s *session) medicalClaims(ctx context.Context) (any, error) {
	out := []map[string]any{}
	err := s.asMember(ctx, func(tx pgx.Tx) error {
		list, err := medical.Claims(ctx, tx, s.hh)
		for _, c := range list {
			m := map[string]any{"claim_id": c.ID, "status": c.Status, "kind": c.Kind}
			put := func(k string, v any, ok bool) {
				if ok {
					m[k] = v
				}
			}
			put("claim_ref", c.ClaimRef, c.ClaimRef != "")
			put("insurer", c.Insurer, c.Insurer != "")
			put("patient", c.Patient, c.Patient != "")
			put("hospital", c.Hospital, c.Hospital != "")
			put("member", c.Member, c.Member != "")
			put("treated_on", isoDay(c.TreatedOn), c.TreatedOn != nil)
			put("status_on", isoDay(c.StatusOn), c.StatusOn != nil)
			put("bill", Rupees(derefOr(c.BillPaise)), c.BillPaise != nil)
			put("claimed", Rupees(derefOr(c.ClaimedPaise)), c.ClaimedPaise != nil)
			put("approved", Rupees(derefOr(c.ApprovedPaise)), c.ApprovedPaise != nil)
			put("settled", Rupees(derefOr(c.SettledPaise)), c.SettledPaise != nil)
			put("still_owed", Rupees(derefOr(c.OwedPaise)), c.OwedPaise != nil)
			put("owed_by", isoDay(c.OwedBy), c.OwedBy != nil)
			put("entry_id", derefOr(c.EntryID), c.EntryID != nil)
			out = append(out, m)
		}
		return err
	})
	return map[string]any{"claims": out}, err
}

// emergencyInfo is emergency_info.
func (s *session) emergencyInfo(ctx context.Context) (any, error) {
	var items []medical.Item
	err := s.asMember(ctx, func(tx pgx.Tx) (err error) { items, err = medical.Items(ctx, tx, s.hh); return })
	return map[string]any{"items": items}, err
}
