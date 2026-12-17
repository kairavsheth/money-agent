package capture

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/debitcard"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// A captured payment always ends up on a registry account, so the member's answer can be posted
// straight away: nobody has to register accounts before the first SMS arrives.
//
//   - An account named by its last 4 digits that the registry doesn't have yet is registered from
//     the message: the bank comes from the sender ID, the member whose phone (or mailbox) saw it is
//     the owner. A registry_prompt asks them to check it.
//   - A payment that names no account (a payment app's notification, say) goes to the member's
//     "Unknown" account, a suspense account, until they add the account it came from.

// autoAccount is what a captured message says about the account it moved money in.
type autoAccount struct {
	HouseholdID, MemberID int64
	Sender                string
	Last4, Kind           string // Kind: bank | card | upi | wallet, or empty
}

// ensureRegistry returns the registry account for a, registering it when the registry doesn't
// have it. q must be the owner role.
func ensureRegistry(ctx context.Context, q db.Q, a autoAccount) (regID, accID int64, err error) {
	if a.Last4 != "" {
		if r, acc, err := findRegistry(ctx, q, a.HouseholdID, a.Sender, Parsed{AccountLast4: a.Last4, AccountKind: a.Kind}); err != nil || r != nil {
			if err != nil {
				return 0, 0, err
			}
			return *r, *acc, nil
		}
		// The message named the kind wrong ("deducted from your HDFC Bank account ending in XX9253"
		// read as a card): the one account the household has with those digits at that bank is it.
		// Never for a debit card: its number is its own, and a credit card registered from it before
		// debit cards existed is fixed by DebitCards, not reused.
		if a.Kind != "" && a.Kind != "debit_card" {
			var reg, acc int64
			err := q.QueryRow(ctx, `SELECT r.id, r.account_id FROM account_registry r
				WHERE r.household_id = $1 AND r.last4 = $2 AND r.archived_at IS NULL AND lower(r.institution) = lower($3)
				  AND (SELECT count(*) FROM account_registry x WHERE x.household_id = $1 AND x.last4 = $2
				       AND x.archived_at IS NULL AND lower(x.institution) = lower($3)) = 1`,
				a.HouseholdID, a.Last4, Institution(a.Sender)).Scan(&reg, &acc)
			if err == nil {
				return reg, acc, nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return 0, 0, err
			}
		}
		// Mail from a sender that isn't a bank (a broker, a fund house) quotes client codes and folio
		// numbers, not account numbers: never a new bank account (prod 2026-12-16: NJ's UCC 1301454
		// became "Bank-1454").
		if Institution(a.Sender) == "Bank" && strings.Contains(a.Sender, "@") {
			return unknownAccount(ctx, q, a.HouseholdID, a.MemberID)
		}
		return autoRegister(ctx, q, a)
	}
	return unknownAccount(ctx, q, a.HouseholdID, a.MemberID)
}

// autoRegister adds the account a names (by its last 4 digits) to the registry.
func autoRegister(ctx context.Context, q db.Q, a autoAccount) (regID, accID int64, err error) {
	inst := Institution(a.Sender)
	tail := ledger.Component(inst) + "-" + a.Last4
	kind, name, ledgerKind := "bank", "Assets:Bank:"+tail, "asset"
	switch a.Kind {
	case "card":
		kind, name, ledgerKind = "card", "Liabilities:Card:"+tail, "liability"
	case "debit_card":
		// Holds a payment only until we know which linked bank account it came from.
		kind, name = "debit_card", "Assets:DebitCard:"+tail
	case "wallet":
		kind, name = "wallet", "Assets:Wallet:"+tail
	}
	var senders []string
	if s := normSender(a.Sender); s != "" && !strings.Contains(s, ".") {
		senders = []string{s}
	}
	last4 := a.Last4
	regID, accID, err = register(ctx, q, a.HouseholdID, a.MemberID, name, ledgerKind, kind, inst, &last4, senders)
	if err != nil {
		return 0, 0, err
	}
	if kind == "debit_card" {
		return regID, accID, askDrawsFrom(ctx, q, a.HouseholdID, a.MemberID, regID, inst, a.Last4, a.Sender)
	}
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: a.HouseholdID, MemberID: &a.MemberID, Kind: "registry_prompt",
		DedupeKey: fmt.Sprintf("registry:auto:%d", regID),
		Title:     fmt.Sprintf("Added %s account ending %s (from %s). Check it's yours and who uses it.", inst, a.Last4, a.Sender),
		Payload: map[string]any{"registry_id": regID, "sender": a.Sender, "last4": a.Last4, "kind": kind,
			"ledger_account": name, "auto_registered": true}})
	return regID, accID, err
}

// unknownAccount is the member's suspense account for payments that name no account.
func unknownAccount(ctx context.Context, q db.Q, hh, member int64) (regID, accID int64, err error) {
	var display string
	if err := q.QueryRow(ctx, `SELECT display_name FROM member WHERE id = $1 AND household_id = $2`, member, hh).Scan(&display); err != nil {
		return 0, 0, fmt.Errorf("member %d: %w", member, err)
	}
	inst := "Unknown " + display
	name := "Assets:Other:" + ledger.Component(inst)
	regID, accID, err = register(ctx, q, hh, member, name, "asset", "other", inst, nil, nil)
	if err != nil {
		return 0, 0, err
	}
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "registry_prompt",
		DedupeKey: fmt.Sprintf("registry:unknown:%d", regID),
		Title:     "Some payments didn't say which account they came from, so they're under Unknown. Add your bank accounts and cards so new ones are matched.",
		Payload:   map[string]any{"registry_id": regID, "ledger_account": name, "unknown": true}})
	return regID, accID, err
}

// register finds the registry account on ledger account name, or creates both.
func register(ctx context.Context, q db.Q, hh, owner int64, name, ledgerKind, kind, inst string, last4 *string, senders []string) (regID, accID int64, err error) {
	if accID, err = ledger.EnsureAccount(ctx, q, hh, name, ledgerKind, nil); err != nil {
		return 0, 0, err
	}
	err = q.QueryRow(ctx, `SELECT id FROM account_registry WHERE account_id = $1`, accID).Scan(&regID)
	if err == nil {
		return regID, accID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, err
	}
	if senders == nil {
		senders = []string{}
	}
	if regID, err = db.NextID(ctx, q, "account_registry"); err != nil {
		return 0, 0, err
	}
	_, err = q.Exec(ctx, `INSERT INTO account_registry (id, household_id, account_id, kind, institution, last4, sender_ids,
		legal_owner_member_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		regID, hh, accID, kind, inst, last4, senders, owner)
	return regID, accID, err
}

// ensureProposalRegistry gives an answered proposal that has no registry account one (the account
// may have been added since, else it is registered now), so the answer can be posted.
func ensureProposalRegistry(ctx context.Context, q db.Q, pr *proposalRow) error {
	var (
		member              int64
		last4, kind, sender *string
		body                string
	)
	if err := q.QueryRow(ctx, `SELECT p.member_id, p.account_last4, p.account_kind, e.sender, e.body_redacted
		FROM txn_proposal p JOIN raw_event e ON e.id = p.raw_event_id WHERE p.id = $1`, pr.id).
		Scan(&member, &last4, &kind, &sender, &body); err != nil {
		return err
	}
	a := autoAccount{HouseholdID: pr.hh, MemberID: member}
	if sender != nil {
		a.Sender = *sender
	}
	if kind != nil {
		a.Kind = *kind
	}
	if last4 != nil {
		a.Last4 = *last4
	} else {
		// Captured before the proposal kept the digits: the redacted text still has them.
		a.Last4 = Last4FromText(body)
	}
	regID, accID, err := ensureRegistry(ctx, q, a)
	if err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET registry_id = $2 WHERE id = $1`, pr.id, regID); err != nil {
		return err
	}
	pr.regID = &regID
	if pr.entryID == nil {
		return attachStatementEntry(ctx, q, pr.id, pr.hh, accID)
	}
	return nil
}

// attachStatementEntry links the proposal to an entry a statement already posted on the account, so
// that answering it reclassifies that entry rather than posting the money twice.
func attachStatementEntry(ctx context.Context, q db.Q, pid, hh, accID int64) error {
	_, err := q.Exec(ctx, `UPDATE txn_proposal p SET entry_id = (
		SELECT e.id FROM journal_entry e JOIN posting po ON po.entry_id = e.id
		JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv'
		WHERE e.household_id = $2 AND po.account_id = $3
		  AND po.amount_paise = CASE WHEN p.direction = 'debit' THEN -p.amount_paise ELSE p.amount_paise END
		  AND e.entry_date BETWEEN p.occurred_on - 3 AND p.occurred_on + 3
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
		ORDER BY abs(e.entry_date - p.occurred_on), e.id LIMIT 1)
		WHERE p.id = $1`, pid, hh, accID)
	return err
}

var maskedLast4 = regexp.MustCompile(`(?i)(?:\bXX|[x*]{2,}|\b(?:a/c|acct|account|card)(?: no\.?)?(?: ending(?: with| in)?)?\s*)(\d{4})\b`)

// Last4FromText reads the account's last 4 digits from a redacted message ("A/c XX1234").
func Last4FromText(s string) string {
	if m := maskedLast4.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// senderBanks maps the bank part of an SMS sender ID (after normSender) to the bank's name.
var senderBanks = map[string]string{
	"HDFCBK": "HDFC", "HDFCBN": "HDFC", "ICICIB": "ICICI", "ICICIT": "ICICI", "SBIINB": "SBI", "SBIPSG": "SBI",
	"SBMSMS": "SBI", "CBSSBI": "SBI", "SBIUPI": "SBI", "ATMSBI": "SBI", "SBICRD": "SBI-Card", "AXISBK": "Axis",
	"AXISMR": "Axis", "KOTAKB": "Kotak", "KOTAKM": "Kotak", "IDFCFB": "IDFC-First", "INDUSB": "IndusInd",
	"YESBNK": "Yes", "PNBSMS": "PNB", "BOBSMS": "BOB", "BOBTXN": "BOB", "CANBNK": "Canara", "UNIONB": "Union",
	"FEDBNK": "Federal", "AUBANK": "AU", "RBLBNK": "RBL", "RBLCRD": "RBL", "SCBANK": "SC", "HSBCIN": "HSBC",
	"CITIBK": "Citi", "AMEXIN": "Amex", "PAYTMB": "Paytm", "IDBIBK": "IDBI", "BOIIND": "BOI", "CENTBK": "Central",
	"IOBCHN": "IOB", "DBSBNK": "DBS", "ONECRD": "OneCard", "JUPITR": "Jupiter", "SLICEIT": "Slice",
}

// bankWords finds a bank in an app package or an unlisted sender ID.
var bankWords = []struct{ word, name string }{
	{"hdfc", "HDFC"}, {"icici", "ICICI"}, {"sbi", "SBI"}, {"axis", "Axis"}, {"kotak", "Kotak"}, {"idfc", "IDFC-First"},
	{"indus", "IndusInd"}, {"yesb", "Yes"}, {"pnb", "PNB"}, {"bob", "BOB"}, {"canara", "Canara"}, {"federal", "Federal"},
	{"rbl", "RBL"}, {"hsbc", "HSBC"}, {"citi", "Citi"}, {"amex", "Amex"}, {"paytm", "Paytm"}, {"phonepe", "PhonePe"},
	{"paisa", "GPay"}, {"cred", "CRED"},
}

// Institution names the bank behind a sender ("VM-HDFCBK-S" is HDFC); an unknown one keeps its ID.
func Institution(sender string) string {
	s := normSender(sender)
	if n, ok := senderBanks[s]; ok {
		return n
	}
	low := strings.ToLower(s)
	for _, b := range bankWords {
		if strings.Contains(low, b.word) {
			return b.name
		}
	}
	if s == "" || strings.Contains(s, ".") {
		return "Bank"
	}
	return s
}

var fourDigits = regexp.MustCompile(`^[0-9]{4}$`)

// keptLast4 and keptKind are what a proposal keeps of the account its message named.
func keptLast4(s string) string {
	if fourDigits.MatchString(s) {
		return s
	}
	return ""
}

func keptKind(s string) string {
	switch s {
	case "bank", "card", "debit_card", "upi", "wallet":
		return s
	}
	return ""
}

// askDrawsFrom opens the card asking which bank account a debit card takes money from. Its chips
// are the holder's accounts at the same bank (home.accountCard).
func askDrawsFrom(ctx context.Context, q db.Q, hh, member, card int64, inst, last4, sender string) error {
	return askDrawsFromKey(ctx, q, hh, member, card, inst, last4, sender, fmt.Sprintf("registry:auto:%d", card))
}

func askDrawsFromKey(ctx context.Context, q db.Q, hh, member, card int64, inst, last4, sender, key string) error {
	choices, err := bankChoices(ctx, q, hh, member, inst, nil)
	if err != nil {
		return err
	}
	_, err = inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &member, Kind: "registry_prompt",
		DedupeKey: key,
		Title:     fmt.Sprintf("Which account does %s draw from?", debitcard.Label(inst, last4)),
		Payload: map[string]any{"registry_id": card, "sender": sender, "last4": last4, "kind": "debit_card",
			"institution": inst, "auto_registered": true, "draws_from": true, "choices": choices}})
	return err
}

// Choice is one bank account offered as a chip.
type Choice struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

// bankChoices: the bank accounts a debit card question offers, likeliest first: the holder's at
// the card's bank, then other members' at that bank. only, when set, limits them to those ids.
func bankChoices(ctx context.Context, q db.Q, hh, member int64, inst string, only []int64) ([]Choice, error) {
	rows, err := q.Query(ctx, `SELECT g.id, COALESCE(g.nickname, g.institution || ' a/c ··' || COALESCE(g.last4, '')),
			m.display_name, g.legal_owner_member_id = $2
		FROM account_registry g JOIN member m ON m.id = g.legal_owner_member_id
		WHERE g.household_id = $1 AND g.kind = 'bank' AND g.archived_at IS NULL
		  AND (cardinality($4::bigint[]) > 0 AND g.id = ANY($4) OR cardinality($4::bigint[]) = 0 AND upper(g.institution) = upper($3))
		ORDER BY g.legal_owner_member_id = $2 DESC, g.verified_at IS NULL, g.id LIMIT 4`, hh, member, inst, only)
	if err != nil {
		return nil, err
	}
	out := []Choice{}
	for rows.Next() {
		var c Choice
		var owner string
		var mine bool
		if err := rows.Scan(&c.ID, &c.Label, &owner, &mine); err != nil {
			rows.Close()
			return nil, err
		}
		if !mine {
			c.Label += " (" + owner + ")"
		}
		out = append(out, c)
	}
	rows.Close()
	return out, rows.Err()
}

// ensureDebitCard finds the debit card a message names, registering it (and asking which account it
// draws from) when new.
func ensureDebitCard(ctx context.Context, q db.Q, a autoAccount) (int64, error) {
	a.Kind = "debit_card"
	reg, _, err := ensureRegistry(ctx, q, a)
	return reg, err
}

// namedKind is the account kind of a parsed message, read from the message's own words where it
// says (debitcard.KindNamed), else the parser's; a card the message calls a debit card is one.
func namedKind(text string, p Parsed) string {
	kind := p.AccountKind
	if k := debitcard.KindNamed(text, keptLast4(p.AccountLast4)); k != "" {
		kind = k
	}
	if kind == "card" && debitcard.IsDebitCardText(text) {
		kind = "debit_card"
	}
	return kind
}
