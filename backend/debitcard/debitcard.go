// Package debitcard books payments made with a debit card to the bank account they came from.
//
// Kairav 2026-12-16: a debit card has its own card number and may draw on several bank accounts;
// any spend or ATM withdrawal may come from a different one. So a debit card (registry kind
// 'debit_card') holds no money of its own. A payment on it is booked to:
//   - the account the message names ("A/c XX5678"), learning that the card draws on it;
//   - else the card's only linked account (debit_card_link);
//   - else it is held on the card's own account (Assets:DebitCard:<bank>-<last4>) until proof says
//     which account paid: the bank's own alert for that account (capture's duplicate check) or its
//     statement line (SettleLine). Never guessed. Asked only when no proof comes (Run).
package debitcard

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

var (
	// explicitDebit: the message says debit card in so many words.
	explicitDebit = regexp.MustCompile(`(?i)\bdebit\s*card\b|\batm\s*card\b`)
	// dcWords: HDFC's card SMS say "Bank Card x0162" and only the block line tells them apart:
	// "SMS BLOCK DC 0162" for a debit card, "BLOCK CC 5774" for a credit card.
	dcWords     = regexp.MustCompile(`(?i)\bblock\s+dc\b|\bDC\s*(?:no\.?\s*)?[x*]*\d{4}\b`)
	creditWords = regexp.MustCompile(`(?i)\bcredit\s*card\b|\bblock\s+cc\b|\bCC\s*(?:no\.?\s*)?[x*]*\d{4}\b`)
	cashWords   = regexp.MustCompile(`(?i)\b(atm|cash withdrawal|cash wdl|withdrawn|nfs\s*wdl|cwdr)\b`)
)

// IsDebitCardText says whether a card payment's message is about a debit card. withdrawal: an ATM
// withdrawal on a "card" that the message doesn't call a credit card is a debit card's.
func IsDebitCardText(text string) bool {
	if explicitDebit.MatchString(text) {
		return true
	}
	if creditWords.MatchString(text) {
		return false
	}
	return dcWords.MatchString(text) || cashWords.MatchString(text)
}

var (
	accountWord = regexp.MustCompile(`(?i)\b(?:a/c|a/c\.|acct|account|ac)\b`)
	cardWord    = regexp.MustCompile(`(?i)\bcard\b`)
	debitWord   = regexp.MustCompile(`(?i)\bdebit\s*card\b`)
)

// KindNamed reads what the message calls the thing whose last 4 digits are last4: "bank" (A/c,
// account), "card" (a card; IsDebitCardText tells which), "debit_card" ("Debit Card ending 0162"),
// or "" when it can't tell. The nearest word before the digits wins: "debited from HDFC Bank Account
// Number XX9260" is an account even though a model read it as a card.
func KindNamed(text, last4 string) string {
	if len(last4) != 4 {
		return ""
	}
	re := regexp.MustCompile(`(?i)(?:^|[^0-9])` + last4 + `(?:[^0-9]|$)`)
	loc := re.FindStringIndex(text)
	if loc == nil {
		return ""
	}
	start := loc[0] - 40
	if start < 0 {
		start = 0
	}
	before := text[start : loc[0]+1]
	acct, card, debit := lastIndex(accountWord, before), lastIndex(cardWord, before), lastIndex(debitWord, before)
	switch {
	case debit >= 0 && debit >= acct:
		return "debit_card"
	case card > acct:
		return "card"
	case acct >= 0:
		return "bank"
	}
	return ""
}

func lastIndex(re *regexp.Regexp, s string) int {
	all := re.FindAllStringIndex(s, -1)
	if len(all) == 0 {
		return -1
	}
	return all[len(all)-1][0]
}

var namedAccount = regexp.MustCompile(`(?i)\b(?:a/c|acct|account)\.?(?:\s*(?:no\.?|number))?\s*(?:ending(?:\s*(?:with|in))?\s*)?[x*]*\s*(\d{4})\b`)

// BankNamed is the bank account a debit card message also names, if any ("Debit Card XX0162 ...
// from A/c XX9260"): last 4 digits other than the card's.
func BankNamed(text, cardLast4 string) string {
	for _, m := range namedAccount.FindAllStringSubmatch(text, -1) {
		if m[1] != cardLast4 {
			return m[1]
		}
	}
	return ""
}

// Links are the bank accounts (registry ids) card draws on, oldest link first.
func Links(ctx context.Context, q db.Q, card int64) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT l.bank_registry_id FROM debit_card_link l
		JOIN account_registry b ON b.id = l.bank_registry_id AND b.archived_at IS NULL
		WHERE l.card_registry_id = $1 ORDER BY l.created_at, l.bank_registry_id`, card)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

var ErrNotBank = errors.New("a debit card draws only on a bank account of the household")

// Link records that card draws on bank. Call SettleSingle once all links are in.
func Link(ctx context.Context, q db.Q, hh, card, bank int64) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account_registry c, account_registry b
		WHERE c.id = $2 AND c.household_id = $1 AND c.kind = 'debit_card'
		  AND b.id = $3 AND b.household_id = $1 AND b.kind = 'bank')`, hh, card, bank).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrNotBank
	}
	if _, err := q.Exec(ctx, `INSERT INTO debit_card_link (household_id, card_registry_id, bank_registry_id)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, hh, card, bank); err != nil {
		return err
	}
	return nil
}

// SettleSingle books everything held on card to its account once it has exactly one.
func SettleSingle(ctx context.Context, q db.Q, hh, card int64, now time.Time) (int, error) {
	return settleSingle(ctx, q, hh, card, now)
}

// PaidFrom picks the registry a debit card payment is booked to: the account the message named
// (bankReg, learnt as a link), else the card's only account, else the card itself (held).
func PaidFrom(ctx context.Context, q db.Q, hh, card int64, bankReg *int64, now time.Time) (int64, error) {
	if bankReg != nil {
		if _, err := q.Exec(ctx, `INSERT INTO debit_card_link (household_id, card_registry_id, bank_registry_id)
			SELECT $1, $2, $3 FROM account_registry WHERE id = $3 AND kind = 'bank' ON CONFLICT DO NOTHING`, hh, card, *bankReg); err != nil {
			return 0, err
		}
		return *bankReg, nil
	}
	links, err := Links(ctx, q, card)
	if err != nil {
		return 0, err
	}
	if len(links) == 1 {
		return links[0], nil
	}
	return card, nil
}

// Siblings are the registries whose alerts can report the same money as reg: reg itself, the
// debit cards that draw on it (a held payment), or the accounts the card reg draws on.
func Siblings(ctx context.Context, q db.Q, reg int64) ([]int64, error) {
	rows, err := q.Query(ctx, `SELECT $1::bigint
		UNION SELECT card_registry_id FROM debit_card_link WHERE bank_registry_id = $1
		UNION SELECT bank_registry_id FROM debit_card_link WHERE card_registry_id = $1`, reg)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// IsCard says whether registry reg is a debit card.
func IsCard(ctx context.Context, q db.Q, reg int64) (bool, error) {
	var kind string
	if err := q.QueryRow(ctx, `SELECT kind FROM account_registry WHERE id = $1`, reg).Scan(&kind); err != nil {
		return false, err
	}
	return kind == "debit_card", nil
}

// Settle books proposal pid, held on its debit card, to bank account bank. Unposted, it simply
// points at bank (and a statement entry already there is attached, so answering it categorises that
// entry). Posted, a move from the card to bank is added with the payment's own date and raw event,
// so it folds into the payment's row. It reports whether anything moved.
func Settle(ctx context.Context, q db.Q, hh, pid, bank int64, by string, now time.Time) (bool, error) {
	var (
		reg, raw, amount int64
		entry            *int64
		direction        string
		on               time.Time
		kind             string
		holdAcc, bankAcc int64
		bankKind         string
	)
	err := q.QueryRow(ctx, `SELECT p.registry_id, p.raw_event_id, p.amount_paise, p.entry_id, p.direction, p.occurred_on,
			r.kind, r.account_id, b.account_id, b.kind
		FROM txn_proposal p JOIN account_registry r ON r.id = p.registry_id
		JOIN account_registry b ON b.id = $3 AND b.household_id = p.household_id
		WHERE p.id = $1 AND p.household_id = $2 FOR UPDATE OF p`, pid, hh, bank).
		Scan(&reg, &raw, &amount, &entry, &direction, &on, &kind, &holdAcc, &bankAcc, &bankKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if kind != "debit_card" || bankKind != "bank" {
		return false, nil
	}
	if _, err := q.Exec(ctx, `INSERT INTO debit_card_link (household_id, card_registry_id, bank_registry_id)
		VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, hh, reg, bank); err != nil {
		return false, err
	}
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET registry_id = $2, card_registry_id = COALESCE(card_registry_id, $3)
		WHERE id = $1`, pid, bank, reg); err != nil {
		return false, err
	}
	signed := amount
	if direction == "debit" {
		signed = -amount
	}
	if entry == nil {
		// A statement may already have posted it on the bank account: attach, so the answer
		// reclassifies that entry rather than posting the money twice.
		if _, err := q.Exec(ctx, `UPDATE txn_proposal p SET entry_id = (
			SELECT e.id FROM journal_entry e JOIN posting po ON po.entry_id = e.id
			JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv'
			WHERE e.household_id = $2 AND po.account_id = $3 AND po.amount_paise = $4
			  AND e.entry_date BETWEEN p.occurred_on - 3 AND p.occurred_on + 3
			  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
			ORDER BY abs(e.entry_date - p.occurred_on), e.id LIMIT 1)
			WHERE p.id = $1`, pid, hh, bankAcc, signed); err != nil {
			return false, err
		}
	} else {
		var held int64
		if err := q.QueryRow(ctx, `SELECT COALESCE(sum(po.amount_paise), 0)::bigint FROM posting po
			JOIN journal_entry e ON e.id = po.entry_id
			WHERE e.household_id = $1 AND e.raw_event_id = $2 AND po.account_id = $3`, hh, raw, holdAcc).Scan(&held); err != nil {
			return false, err
		}
		if held != 0 {
			var label string
			if err := q.QueryRow(ctx, `SELECT COALESCE(nickname, institution || ' a/c ··' || COALESCE(last4, ''))
				FROM account_registry WHERE id = $1`, bank).Scan(&label); err != nil {
				return false, err
			}
			createdBy := "system"
			if by == "user" {
				createdBy = "user"
			}
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: on, Narration: "Paid from " + label,
				RawEventID: &raw, CreatedBy: createdBy,
				Postings: []ledger.Posting{{AccountID: holdAcc, Paise: -held}, {AccountID: bankAcc, Paise: held}}}); err != nil {
				return false, err
			}
		}
	}
	_, err = q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = $3
		WHERE household_id = $1 AND kind = 'debit_card_paid_from' AND status = 'open' AND (payload->>'proposal_id')::bigint = $2`,
		hh, pid, now)
	return true, err
}

// SettleLine: a bank statement line on bank (paise signed, money out negative) is proof for a
// payment held on a debit card that draws on bank: same amount and direction within three days.
func SettleLine(ctx context.Context, q db.Q, hh, bank, paise int64, on, now time.Time) (bool, error) {
	direction, amount := "credit", paise
	if paise < 0 {
		direction, amount = "debit", -paise
	}
	var pid int64
	err := q.QueryRow(ctx, `SELECT p.id FROM txn_proposal p
		JOIN account_registry c ON c.id = p.registry_id AND c.kind = 'debit_card'
		JOIN debit_card_link l ON l.card_registry_id = c.id AND l.bank_registry_id = $2
		WHERE p.household_id = $1 AND p.status <> 'rejected' AND p.amount_paise = $3 AND p.direction = $4
		  AND p.occurred_on BETWEEN $5::date - 3 AND $5::date + 3
		ORDER BY abs(p.occurred_on - $5::date), p.id LIMIT 1`, hh, bank, amount, direction, on).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return Settle(ctx, q, hh, pid, bank, "statement", now)
}

// settleSingle books everything held on card to its account once it has exactly one.
func settleSingle(ctx context.Context, q db.Q, hh, card int64, now time.Time) (int, error) {
	links, err := Links(ctx, q, card)
	if err != nil || len(links) != 1 {
		return 0, err
	}
	rows, err := q.Query(ctx, `SELECT id FROM txn_proposal WHERE household_id = $1 AND registry_id = $2 AND status <> 'rejected'
		ORDER BY id`, hh, card)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		ok, err := Settle(ctx, q, hh, id, links[0], "debit_card", now)
		if err != nil {
			return n, err
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// proofOnStatement: a held payment whose bank statement line was imported before it was captured.
func proofOnStatement(ctx context.Context, q db.Q, hh, pid int64) (*int64, error) {
	var bank int64
	err := q.QueryRow(ctx, `SELECT l.bank_registry_id FROM txn_proposal p
		JOIN debit_card_link l ON l.card_registry_id = p.registry_id
		JOIN account_registry b ON b.id = l.bank_registry_id
		JOIN posting po ON po.account_id = b.account_id
		  AND po.amount_paise = CASE WHEN p.direction = 'debit' THEN -p.amount_paise ELSE p.amount_paise END
		JOIN journal_entry e ON e.id = po.entry_id AND e.entry_date BETWEEN p.occurred_on - 3 AND p.occurred_on + 3
		JOIN raw_event r ON r.id = e.raw_event_id AND r.source = 'csv'
		WHERE p.id = $1 AND p.household_id = $2
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal x WHERE x.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM raw_event_entry x WHERE x.entry_id = e.id AND x.kind = 'statement_line')
		ORDER BY abs(e.entry_date - p.occurred_on), e.id LIMIT 1`, pid, hh).Scan(&bank)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &bank, err
}

// SettleFromStatement books held payment pid to the linked account whose statement already has it.
func SettleFromStatement(ctx context.Context, q db.Q, hh, pid int64, now time.Time) (bool, error) {
	bank, err := proofOnStatement(ctx, q, hh, pid)
	if err != nil || bank == nil {
		return false, err
	}
	return Settle(ctx, q, hh, pid, *bank, "statement", now)
}

// Label names a debit card for people: "HDFC debit card ··0162".
func Label(institution, last4 string) string {
	return strings.TrimSpace(fmt.Sprintf("%s debit card ··%s", institution, last4))
}
