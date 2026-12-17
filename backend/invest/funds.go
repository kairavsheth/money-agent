package invest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/docread"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/match"
	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/parsers"
)

// A broker keeps the client's money in a running account: contract notes add to it or draw on it,
// the client pays in from the bank, and the broker pays the balance out to the bank when asked or
// at the monthly or quarterly settlement. So each broker and client code has a funds account
// (Assets:Broker:<broker>:<code>:Funds, a 'wallet' in the registry, owned by the demat's owner):
//
//   - a contract note posts its net to the funds account, never to the bank (cn_import);
//   - a bank debit to the broker or a credit from it is a transfer between the bank and the funds
//     account, like a household transfer: neither spending nor income (ReconcileFunds);
//   - a payout email is matched to the bank credit it announces (ReconcilePayouts);
//   - a funds statement's closing balance is compared with the funds account (RecordFundsStatement).
//
// Mutual funds have no funds account: a CAS purchase, redemption or dividend payout is matched to
// its bank entry directly (fund_settlement).

const (
	// FundsWindowDays is how far apart a payout email's or a CAS line's date and the bank entry's may be.
	FundsWindowDays = 3
	// FundsGraceDays is how long a payout, a broker credit or a CAS line waits for its other half
	// before an inbox item opens.
	FundsGraceDays = 3
	// fundsLookback bounds how far back bank lines are booked to brokers: as far as reports look, so
	// a backfill's older pay-ins and payouts are booked too (120 days left NJ's April–August ones out).
	fundsLookback = reportLookback
	// reportLookback bounds how far back unmatched items are reported.
	reportLookback = 400 * 24 * time.Hour
)

// FundsAccount is a broker's funds account in the registry.
type FundsAccount struct {
	RegistryID int64
	AccountID  int64
}

// fundsAccount is the funds account for a demat account, created on first use. The client code
// names it (the note's, else the registry's last four digits).
func fundsAccount(ctx context.Context, q db.Q, hh, dematReg, ownerID int64, institution string, last4 *string, broker, clientCode string) (*FundsAccount, error) {
	var f FundsAccount
	err := q.QueryRow(ctx, `SELECT f.registry_id, r.account_id FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id
		WHERE f.demat_registry_id = $1`, dematReg).Scan(&f.RegistryID, &f.AccountID)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return &f, err
	}
	code := strings.ToUpper(strings.TrimSpace(clientCode))
	if code == "" && last4 != nil {
		code = *last4
	}
	if code == "" {
		code = fmt.Sprintf("demat-%d", dematReg)
	}
	if broker == "" {
		broker = contractnote.BrokerSlug(institution)
	}
	name := institution
	if strings.TrimSpace(name) == "" {
		name = broker
	}
	owner := ownerID
	if f.AccountID, err = ledger.EnsureAccount(ctx, q, hh,
		"Assets:Broker:"+ledger.Component(name)+":"+ledger.Component(code)+":Funds", "asset", &owner); err != nil {
		return nil, err
	}
	if f.RegistryID, err = db.NextID(ctx, q, "account_registry"); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO account_registry (id, household_id, account_id, kind, institution, legal_owner_member_id,
		purpose, spend_default, visibility)
		SELECT $1, $2, $3, 'wallet', institution, legal_owner_member_id, 'investment', 'owner', visibility
		FROM account_registry WHERE id = $4`, f.RegistryID, hh, f.AccountID, dematReg); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO account_access (registry_id, member_id, role)
		SELECT $1, member_id, role FROM account_access WHERE registry_id = $2`, f.RegistryID, dematReg); err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `INSERT INTO broker_funds (registry_id, household_id, owner_member_id, demat_registry_id, broker, client_code)
		VALUES ($1, $2, $3, $4, $5, $6)`, f.RegistryID, hh, ownerID, dematReg, broker, code); err != nil {
		return nil, err
	}
	return &f, nil
}

// wallet is a funds account as the daily run sees it.
type wallet struct {
	reg, acc, owner int64
	broker, code    string
	institution     string
	words           []string // distinctive words of the institution: all must appear
	aliases         []string // names the broker goes by in narrations and VPAs: any may appear
}

// brokerAliases are what known brokers are called in bank narrations and UPI handles, by slug.
var brokerAliases = map[string][]string{
	"zerodha": {"zerodha"},
	"groww":   {"groww", "gr0ww", "nextbillion"},
	"upstox":  {"upstox", "rksv"},
	"angel":   {"angelone", "angel one", "angel broking"},
	"dhan":    {"dhan", "raise securities"},
	"5paisa":  {"5paisa"},
	// NJ's broking arm: UPI/IMPS to its broking account ("NJ INDIA INVEST PVT LTD B", "... N", the
	// njwealth.cm.brk VPA) and payouts that carry the client code ("NJ INDIA INVES-1301454-BSE-CAPS").
	// Plain "NJ INDIA INVES" credits and ACH debits are NJ's fund business, not the broker (Kairav's
	// books, 2026-12-16).
	"nj": {"nj india invest pvt ltd b", "nj india invest pvt ltd n", "njwealth.cm.brk", "-bse-caps", "-nse-caps"},
}

// mandateWords mark a debit taken on a mandate (ACH, NACH, e-mandate): a SIP or a fund house, never
// a pay-in to a broker's funds account.
var mandateWords = regexp.MustCompile(`(?i)\b(?:n?ach\s*d|nach|umrn|ecs)\b`)

// notFundsWords mark money that goes through a broker's name without touching its funds account: an
// IPO application or its refund (blocked and debited by the exchange: "IPO JPLGROWW...", "NSE INDIA
// LIMITED ... Application No. NSEGROWW..."), and mutual-fund orders settled by the clearing house
// ("groww.ncl", "MUTUAL FUNDS NCL"). Groww 2063, 2026-12-17: four such debits made the funds account
// ₹51,000 richer than Groww's statement.
var notFundsWords = regexp.MustCompile(`(?i)\bipo\b|application\s*no|\basba\b|nse\s*india\s*limited|\bnse[a-z]*groww|\.ncl\b|\bncl\b|mutual\s*funds?`)

// genericBrokerWords don't identify a broker on their own.
var genericBrokerWords = map[string]bool{"broking": true, "brokers": true, "broker": true, "securities": true, "capital": true,
	"stock": true, "stocks": true, "share": true, "shares": true, "ltd": true, "limited": true, "pvt": true, "private": true,
	"india": true, "financial": true, "services": true, "demat": true, "invest": true, "investments": true, "and": true,
	"the": true, "of": true, "co": true, "company": true, "bank": true}

func wallets(ctx context.Context, q db.Q, hh int64) ([]wallet, error) {
	rows, err := q.Query(ctx, `SELECT f.registry_id, r.account_id, f.owner_member_id, f.broker, f.client_code, r.institution
		FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id WHERE f.household_id = $1 ORDER BY f.registry_id`, hh)
	if err != nil {
		return nil, err
	}
	var out []wallet
	var w wallet
	_, err = pgx.ForEachRow(rows, []any{&w.reg, &w.acc, &w.owner, &w.broker, &w.code, &w.institution}, func() error {
		x := w
		x.words = nil
		for t := range match.Tokens(x.institution) {
			if !genericBrokerWords[t] && len(t) >= 3 {
				x.words = append(x.words, t)
			}
		}
		sort.Strings(x.words)
		x.aliases = append([]string(nil), brokerAliases[x.broker]...)
		if len(x.broker) >= 4 && !strings.Contains(x.broker, " ") {
			x.aliases = append(x.aliases, x.broker)
		}
		out = append(out, x)
		return nil
	})
	return out, err
}

// names says whether text names the wallet's broker.
func (w wallet) names(text string) bool {
	lower := strings.ToLower(text)
	for _, a := range w.aliases {
		if strings.Contains(lower, a) {
			return true
		}
	}
	if len(w.words) == 0 {
		return false
	}
	got := match.Tokens(text)
	for _, t := range w.words {
		if !got[t] {
			return false
		}
	}
	return true
}

// bankLine is a bank entry not yet explained: a statement line against a non-registry account, or
// an unanswered phone proposal.
type bankLine struct {
	entry, proposal *int64
	reg, owner      int64
	last4           string
	date            time.Time
	paise           int64 // + into the bank, - out of it
	text            string
}

func (b bankLine) key() string {
	if b.entry != nil {
		return fmt.Sprintf("e%d", *b.entry)
	}
	return fmt.Sprintf("p%d", *b.proposal)
}

// openBankLines are the household's bank entries since from that nothing explains yet.
func openBankLines(ctx context.Context, q db.Q, hh int64, from time.Time) ([]bankLine, error) {
	var out []bankLine
	rows, err := q.Query(ctx, `SELECT e.id, r.id, r.legal_owner_member_id, COALESCE(r.last4, ''), e.entry_date, p.amount_paise, e.narration
		FROM journal_entry e
		JOIN posting p ON p.entry_id = e.id
		JOIN account_registry r ON r.account_id = p.account_id AND r.kind = 'bank'
		WHERE e.household_id = $1 AND e.entry_date >= $2 AND e.reverses_id IS NULL
		  AND (SELECT count(*) FROM posting x WHERE x.entry_id = e.id) = 2
		  AND NOT EXISTS (SELECT 1 FROM posting x JOIN account_registry rx ON rx.account_id = x.account_id
		                  WHERE x.entry_id = e.id AND x.id <> p.id)
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM txn_proposal tp WHERE tp.entry_id = e.id
		      AND NOT EXISTS (SELECT 1 FROM account ca WHERE ca.id = tp.category_account_id AND ca.name LIKE 'Assets:Investing:%'))
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE e.id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement s WHERE s.entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM splitwise_match m WHERE m.bank_entry_id = e.id)
		  AND NOT EXISTS (SELECT 1 FROM raw_event re WHERE re.id = e.raw_event_id AND re.source = 'splitwise')
		  AND NOT EXISTS (SELECT 1 FROM raw_event re WHERE re.id = e.raw_event_id AND re.source = 'email' AND re.sender ~* $3)
		ORDER BY e.entry_date, e.id`, hh, from, marketMailRe)
	if err != nil {
		return nil, err
	}
	var b bankLine
	var eid int64
	if _, err := pgx.ForEachRow(rows, []any{&eid, &b.reg, &b.owner, &b.last4, &b.date, &b.paise, &b.text}, func() error {
		x := b
		id := eid
		x.entry = &id
		out = append(out, x)
		return nil
	}); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `SELECT p.id, r.id, r.legal_owner_member_id, COALESCE(r.last4, ''), p.occurred_on,
		CASE WHEN p.direction = 'debit' THEN -p.amount_paise ELSE p.amount_paise END,
		concat_ws(' ', p.counterparty, p.merchant_key, re.body_redacted)
		FROM txn_proposal p
		JOIN account_registry r ON r.id = p.registry_id AND r.kind = 'bank'
		LEFT JOIN raw_event re ON re.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.status = 'pending' AND p.occurred_on >= $2
		  AND NOT (re.source = 'email' AND re.sender ~* $3)
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE p.entry_id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement s WHERE s.entry_id = p.entry_id)
		ORDER BY p.occurred_on, p.id`, hh, from, marketMailRe)
	if err != nil {
		return nil, err
	}
	var pid int64
	b = bankLine{}
	_, err = pgx.ForEachRow(rows, []any{&pid, &b.reg, &b.owner, &b.last4, &b.date, &b.paise, &b.text}, func() error {
		x := b
		id := pid
		x.proposal = &id
		out = append(out, x)
		return nil
	})
	return out, err
}

// marketMailRe matches the sender of mail from an exchange, broker, depository, registrar or fund
// platform. Such mail ("SIP will be debited on…", "IPO reported to the exchange", "withdrawal
// processed") tells of money but never moved it: only the bank's own line did. A payment read from it
// is never a pay-in or payout (Kairav's books, 2026-12-16: three such mails were booked to the
// funds accounts, one of them twice over the real bank credit).
var marketMailRe = func() string {
	q := make([]string, len(docread.MarketSenders))
	for i, d := range docread.MarketSenders {
		q[i] = regexp.QuoteMeta(d)
	}
	return `[@.](` + strings.Join(q, "|") + `)>?\s*$`
}()

// undoMarketMail takes back broker transfers booked from a market sender's own mail: the entry (or
// its reclassification) is reversed, the transfer dropped and the payment set aside as not a bank
// transaction. Idempotent: what it takes back is gone the next time.
func undoMarketMail(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT t.entry_id, t.reclass_entry_id, p.id FROM broker_transfer t
		JOIN journal_entry e ON e.id = t.entry_id
		JOIN raw_event re ON re.id = e.raw_event_id
		LEFT JOIN txn_proposal p ON p.entry_id = t.entry_id
		WHERE t.household_id = $1 AND re.source = 'email' AND re.sender ~* $2`, hh, marketMailRe)
	if err != nil {
		return 0, err
	}
	type bad struct {
		entry    int64
		reclass  *int64
		proposal *int64
	}
	var bads []bad
	var b bad
	if _, err := pgx.ForEachRow(rows, []any{&b.entry, &b.reclass, &b.proposal}, func() error { bads = append(bads, b); return nil }); err != nil {
		return 0, err
	}
	// Payments made from such mail that no broker transfer took: set aside too (reversed if posted).
	rows, err = q.Query(ctx, `SELECT p.entry_id, p.id FROM txn_proposal p JOIN raw_event re ON re.id = p.raw_event_id
		WHERE p.household_id = $1 AND p.status <> 'rejected' AND re.source = 'email' AND re.sender ~* $2
		  AND NOT EXISTS (SELECT 1 FROM broker_transfer t WHERE t.entry_id = p.entry_id)`, hh, marketMailRe)
	if err != nil {
		return 0, err
	}
	var loose []bad
	var l bad
	if _, err := pgx.ForEachRow(rows, []any{&l.reclass, &l.proposal}, func() error { loose = append(loose, l); return nil }); err != nil {
		return 0, err
	}
	undone := len(bads) + len(loose)
	const why = "A broker's or fund house's own mail, not a bank's: it moved no money; kept as context for the bank's payment"
	for _, b := range bads {
		undo := b.entry
		if b.reclass != nil {
			undo = *b.reclass
		}
		if _, err := q.Exec(ctx, `DELETE FROM broker_transfer WHERE entry_id = $1`, b.entry); err != nil {
			return 0, err
		}
		if _, err := ledger.Reverse(ctx, q, hh, undo, "Undone: "+why, "system"); err != nil {
			return 0, err
		}
		if b.proposal != nil {
			loose = append(loose, bad{proposal: b.proposal})
		}
	}
	for _, b := range loose {
		if b.reclass != nil { // here: the proposal's own posted entry
			if _, err := ledger.Reverse(ctx, q, hh, *b.reclass, "Undone: "+why, "system"); err != nil {
				return 0, err
			}
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'rejected', decided_by = 'not_bank', decided_at = $2,
			note = COALESCE(note, $3) WHERE id = $1`, *b.proposal, now, why); err != nil {
			return 0, err
		}
		// The mail becomes a notice: matched to the bank's own payment as context, or asked about.
		if err := parsers.NoticeFromProposal(ctx, q, *b.proposal); err != nil {
			return 0, err
		}
	}
	return undone, nil
}

// undoReversedLines drops broker transfers whose bank entry has since been reversed (a statement
// line taken back because an SMS of the same payment is in the books, or a reading that didn't add
// up), reversing the reclassification into the funds account with it. Without this the funds account
// kept the money twice: prod 2026-12-17, twelve NJ 3530 pay-ins (₹6.95 lakh) whose statement lines
// capture.ReconcileStatements took back while their SMS copies were booked too. Idempotent.
func undoReversedLines(ctx context.Context, q db.Q, hh int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT t.entry_id, t.reclass_entry_id FROM broker_transfer t
		WHERE t.household_id = $1 AND EXISTS (SELECT 1 FROM journal_entry x WHERE x.reverses_id = t.entry_id)`, hh)
	if err != nil {
		return 0, err
	}
	type gone struct {
		entry   int64
		reclass *int64
	}
	var list []gone
	var g gone
	if _, err := pgx.ForEachRow(rows, []any{&g.entry, &g.reclass}, func() error { list = append(list, g); return nil }); err != nil {
		return 0, err
	}
	for _, g := range list {
		if _, err := q.Exec(ctx, `DELETE FROM broker_transfer WHERE entry_id = $1`, g.entry); err != nil {
			return 0, err
		}
		if g.reclass == nil {
			continue
		}
		var reversed bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE reverses_id = $1)`, *g.reclass).Scan(&reversed); err != nil {
			return 0, err
		}
		if !reversed {
			if _, err := ledger.Reverse(ctx, q, hh, *g.reclass, "Undone: its bank line was taken back", "system"); err != nil {
				return 0, err
			}
		}
	}
	return len(list), nil
}

// undoNotFunds takes back name-matched broker transfers whose bank line is an IPO application or a
// mutual-fund order (notFundsWords). A statement line's reclassification is reversed; a payment posted
// straight to the funds account is moved to Uncategorized and asked about again; a repeat already
// left out only loses its transfer row. Idempotent.
func undoNotFunds(ctx context.Context, q db.Q, hh int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT t.entry_id, t.reclass_entry_id, t.funds_registry_id, t.amount_paise,
			concat_ws(' ', e.narration, re.body_redacted), p.id, COALESCE(p.status, ''), e.entry_date
		FROM broker_transfer t JOIN journal_entry e ON e.id = t.entry_id
		LEFT JOIN raw_event re ON re.id = e.raw_event_id
		LEFT JOIN txn_proposal p ON p.entry_id = t.entry_id
		WHERE t.household_id = $1 AND t.matched_by = 'name'`, hh)
	if err != nil {
		return 0, err
	}
	type bad struct {
		entry    int64
		reclass  *int64
		funds    int64
		paise    int64
		text     string
		proposal *int64
		status   string
		day      time.Time
	}
	var list []bad
	var b bad
	if _, err := pgx.ForEachRow(rows, []any{&b.entry, &b.reclass, &b.funds, &b.paise, &b.text, &b.proposal, &b.status, &b.day}, func() error {
		if notFundsWords.MatchString(b.text) {
			list = append(list, b)
		}
		return nil
	}); err != nil {
		return 0, err
	}
	const why = "Not money into the broker's funds account: an IPO application or a mutual-fund order"
	for _, b := range list {
		if _, err := q.Exec(ctx, `DELETE FROM broker_transfer WHERE entry_id = $1`, b.entry); err != nil {
			return 0, err
		}
		switch {
		case b.reclass != nil:
			var reversed bool
			if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE reverses_id = $1)`, *b.reclass).Scan(&reversed); err != nil {
				return 0, err
			}
			if !reversed {
				if _, err := ledger.Reverse(ctx, q, hh, *b.reclass, "Undone: "+why, "system"); err != nil {
					return 0, err
				}
			}
		case b.proposal != nil && b.status != "rejected":
			// Posted straight to the funds account: move it to Uncategorized and ask about it again.
			var fundsAcc int64
			if err := q.QueryRow(ctx, `SELECT account_id FROM account_registry WHERE id = $1`, b.funds).Scan(&fundsAcc); err != nil {
				return 0, err
			}
			key := ledger.KeyUncategorizedExpense
			if b.paise > 0 {
				key = ledger.KeyUncategorizedIncome
			}
			uncat, err := ledger.SystemAccount(ctx, q, hh, key)
			if err != nil {
				return 0, err
			}
			// The bank side moved -paise; the funds account holds +(-paise). Move that to Uncategorized.
			if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: b.day, Narration: "Undone: " + why,
				RawEventID: rawOf(ctx, q, b.entry), CreatedBy: "system",
				Postings: []ledger.Posting{{AccountID: fundsAcc, Paise: b.paise}, {AccountID: uncat, Paise: -b.paise}}}); err != nil {
				return 0, err
			}
			if _, err := q.Exec(ctx, `UPDATE txn_proposal SET status = 'pending', decided_by = NULL, decided_at = NULL,
				category_account_id = $2 WHERE id = $1`, *b.proposal, uncat); err != nil {
				return 0, err
			}
			if _, err := q.Exec(ctx, `UPDATE nudge SET status = 'pending', answered_at = NULL, answer = NULL
				WHERE proposal_id = $1 AND status = 'answered' AND answer->>'household_transfer' = 'true'`, *b.proposal); err != nil {
				return 0, err
			}
		}
	}
	return len(list), nil
}

func rawOf(ctx context.Context, q db.Q, entry int64) *int64 {
	var raw *int64
	_ = q.QueryRow(ctx, `SELECT raw_event_id FROM journal_entry WHERE id = $1`, entry).Scan(&raw)
	return raw
}

// reclassify moves a bank line's other side (Uncategorized, usually) into account, and returns the
// bank entry and the reclassifying entry (nil for a proposal, which is placed straight there).
func reclassify(ctx context.Context, q db.Q, hh int64, b bankLine, account int64, narration string, now time.Time) (entry int64, reclass *int64, err error) {
	if b.proposal != nil {
		e, err := capture.PostTransfer(ctx, q, *b.proposal, account, now)
		if err != nil {
			return 0, nil, err
		}
		if e == nil {
			return 0, nil, fmt.Errorf("proposal %d was not posted", *b.proposal)
		}
		return *e, nil, nil
	}
	// Where the other side sits now (a member may have filed it under Investments since), not where
	// it was first posted.
	var counter, paise int64
	var day time.Time
	if err := q.QueryRow(ctx, `SELECT p.account_id, p.amount_paise, e.entry_date FROM journal_entry e CROSS JOIN LATERAL entry_lines(e.id) p
		WHERE e.id = $1 AND NOT EXISTS (SELECT 1 FROM account_registry r WHERE r.account_id = p.account_id)
		ORDER BY abs(p.amount_paise) DESC LIMIT 1`, *b.entry).
		Scan(&counter, &paise, &day); err != nil {
		return 0, nil, err
	}
	// A payment the member filed under Investments now sits in the exact holding's account.
	if _, err := q.Exec(ctx, `UPDATE txn_proposal SET category_account_id = $2 WHERE entry_id = $1 AND category_account_id = $3`,
		*b.entry, account, counter); err != nil {
		return 0, nil, err
	}
	id, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: hh, Date: day, CreatedBy: "system", Narration: narration,
		Postings: []ledger.Posting{{AccountID: counter, Paise: -paise}, {AccountID: account, Paise: paise}}})
	if err != nil {
		return 0, nil, err
	}
	return *b.entry, &id, nil
}

func bookBroker(ctx context.Context, q db.Q, hh int64, b bankLine, w wallet, payout *int64, by string, now time.Time) error {
	narr := fmt.Sprintf("Pay-in to %s (%s)", w.institution, w.code)
	if b.paise > 0 {
		narr = fmt.Sprintf("Payout from %s (%s)", w.institution, w.code)
	}
	entry, reclass, err := reclassify(ctx, q, hh, b, w.acc, narr, now)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO broker_transfer (entry_id, household_id, owner_member_id, funds_registry_id, bank_registry_id,
		amount_paise, reclass_entry_id, payout_id, matched_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		entry, hh, w.owner, w.reg, b.reg, b.paise, reclass, payout, by)
	return err
}

// FundsResult is what one run of ReconcileFunds did.
type FundsResult struct {
	BrokerTransfers int `json:"broker_transfers"`
	PayoutsMatched  int `json:"payouts_matched"`
	FundsMatched    int `json:"mutual_fund_lines_matched"`
	PayoutItems     int `json:"unmatched_payout_items"`
	BrokerTxnItems  int `json:"unmatched_broker_entry_items"`
	MFItems         int `json:"unmatched_mutual_fund_items"`
	FundsMismatches int `json:"funds_mismatch_items"`
	Resolved        int `json:"items_resolved"`
	Undone          int `json:"market_mail_transfers_undone"`
	ReversedLines   int `json:"reversed_line_transfers_undone"`
	NotFunds        int `json:"not_funds_transfers_undone"`
}

// ReconcileFunds books the household's bank entries with brokers as transfers with their funds
// accounts, matches payout emails and mutual-fund CAS lines to bank entries, checks funds
// statements, and opens or resolves inbox items. Idempotent. q must be the system pool.
func ReconcileFunds(ctx context.Context, q db.Q, hh int64, now time.Time) (*FundsResult, error) {
	return reconcileFunds(ctx, q, hh, now, true)
}

// BookFunds is ReconcileFunds without the inbox: it runs before transfers are paired and spending
// attributed, so a payment to a broker or a fund house is never counted as spending.
func BookFunds(ctx context.Context, q db.Q, hh int64, now time.Time) (*FundsResult, error) {
	return reconcileFunds(ctx, q, hh, now, false)
}

func reconcileFunds(ctx context.Context, q db.Q, hh int64, now time.Time, report bool) (*FundsResult, error) {
	res := &FundsResult{}
	today := istDay(now)
	ws, err := wallets(ctx, q, hh)
	if err != nil {
		return nil, err
	}
	if res.Undone, err = undoMarketMail(ctx, q, hh, now); err != nil {
		return nil, err
	}
	if res.ReversedLines, err = undoReversedLines(ctx, q, hh); err != nil {
		return nil, err
	}
	if res.NotFunds, err = undoNotFunds(ctx, q, hh); err != nil {
		return nil, err
	}
	lines, err := openBankLines(ctx, q, hh, today.Add(-fundsLookback))
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}

	// 1. Payout emails: the bank credit of the amount, on the account the email names.
	if err := matchPayouts(ctx, q, hh, ws, lines, used, res, now); err != nil {
		return nil, err
	}

	// 2. Bank entries that name a broker: a transfer with that broker's funds account.
	ambiguous := map[string][]wallet{}
	for _, b := range lines {
		if used[b.key()] {
			continue
		}
		if b.paise < 0 && mandateWords.MatchString(b.text) || notFundsWords.MatchString(b.text) {
			continue
		}
		var hits []wallet
		for _, w := range ws {
			if w.owner == b.owner && w.names(b.text) {
				hits = append(hits, w)
			}
		}
		if len(hits) > 1 {
			// Several accounts with one broker: the client code in the narration decides.
			var byCode []wallet
			for _, w := range hits {
				if codeIn(b.text, w.code) {
					byCode = append(byCode, w)
				}
			}
			if len(byCode) == 1 {
				hits = byCode
			}
		}
		switch len(hits) {
		case 0:
			continue
		case 1:
			if err := bookBroker(ctx, q, hh, b, hits[0], nil, "name", now); err != nil {
				return nil, err
			}
			used[b.key()] = true
			res.BrokerTransfers++
		default:
			ambiguous[b.key()] = hits
		}
	}

	// 3. Mutual funds settle with the bank directly.
	if err := matchFundLines(ctx, q, hh, lines, used, res, now); err != nil {
		return nil, err
	}

	if !report {
		// Cards already asked follow the books between daily reports (a fix, a late contract note):
		// their figures update, and one that now agrees closes.
		n, err := refreshFundsCards(ctx, q, hh)
		res.Resolved += n
		return res, err
	}
	if err := reportFunds(ctx, q, hh, today, lines, ambiguous, res); err != nil {
		return nil, err
	}
	return res, nil
}

// codeIn says whether text carries a client code (as a word, or its digits when it has four or more).
func codeIn(text, code string) bool {
	if code == "" {
		return false
	}
	if match.Tokens(text)[strings.ToLower(code)] {
		return true
	}
	d := digitsOf(code)
	return len(d) >= 4 && strings.Contains(digitsOf(text), d)
}

type payout struct {
	id, member int64
	funds      *int64
	broker     string
	code       string
	paise      int64
	paidOn     time.Time
	last4      string
}

func matchPayouts(ctx context.Context, q db.Q, hh int64, ws []wallet, lines []bankLine, used map[string]bool, res *FundsResult, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT p.id, p.member_id, p.funds_registry_id, p.broker, p.client_code, p.amount_paise, p.paid_on,
		COALESCE(p.bank_last4, '')
		FROM broker_payout p WHERE p.household_id = $1 AND p.paid_on >= $2
		  AND NOT EXISTS (SELECT 1 FROM broker_transfer t WHERE t.payout_id = p.id)
		ORDER BY p.paid_on, p.id`, hh, istDay(now).Add(-fundsLookback))
	if err != nil {
		return err
	}
	var ps []payout
	var p payout
	if _, err := pgx.ForEachRow(rows, []any{&p.id, &p.member, &p.funds, &p.broker, &p.code, &p.paise, &p.paidOn, &p.last4},
		func() error { ps = append(ps, p); return nil }); err != nil {
		return err
	}
	for _, p := range ps {
		// The funds accounts the payout can be from: the one it names, else the broker's accounts of
		// the recipient (or anyone's, for a shared mailbox), narrowed by client code.
		var cands []wallet
		for _, w := range ws {
			if p.funds != nil && w.reg == *p.funds {
				cands = append(cands, w)
			}
		}
		if p.funds == nil {
			for _, w := range ws {
				if p.code != "" && strings.EqualFold(w.code, p.code) {
					cands = append(cands, w)
				}
			}
			if len(cands) == 0 {
				for _, w := range ws {
					if p.broker != "" && (w.broker == p.broker || w.names(p.broker)) {
						cands = append(cands, w)
					}
				}
			}
		}
		if len(cands) > 1 {
			var mine []wallet
			for _, w := range cands {
				if w.owner == p.member {
					mine = append(mine, w)
				}
			}
			if len(mine) > 0 {
				cands = mine
			}
		}
		if len(cands) != 1 {
			continue
		}
		w := cands[0]
		// Already booked by name: link the email to it.
		var linked int64
		err := q.QueryRow(ctx, `UPDATE broker_transfer t SET payout_id = $1, matched_by = 'payout'
			WHERE t.entry_id = (SELECT t2.entry_id FROM broker_transfer t2 JOIN journal_entry e ON e.id = t2.entry_id
			  JOIN account_registry r ON r.id = t2.bank_registry_id
			  WHERE t2.household_id = $2 AND t2.funds_registry_id = $3 AND t2.payout_id IS NULL AND t2.amount_paise = $4
			    AND abs(e.entry_date - $5::date) <= $6 AND ($7 = '' OR r.last4 IS NULL OR r.last4 = $7)
			  ORDER BY abs(e.entry_date - $5::date), t2.entry_id LIMIT 1)
			RETURNING t.entry_id`, p.id, hh, w.reg, p.paise, p.paidOn, FundsWindowDays, p.last4).Scan(&linked)
		if err == nil {
			res.PayoutsMatched++
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var best []int
		for i, b := range lines {
			if used[b.key()] || b.paise != p.paise || b.owner != w.owner || match.DayDistance(b.date, p.paidOn) > FundsWindowDays {
				continue
			}
			if p.last4 != "" && b.last4 != "" && b.last4 != p.last4 {
				continue
			}
			best = append(best, i)
		}
		i, ok := pickLine(lines, best, p.paidOn, w.institution+" "+w.broker)
		if !ok {
			continue
		}
		pid := p.id
		if err := bookBroker(ctx, q, hh, lines[i], w, &pid, "payout", now); err != nil {
			return err
		}
		used[lines[i].key()] = true
		res.BrokerTransfers++
		res.PayoutsMatched++
	}
	return nil
}

// pickLine chooses among candidate lines: the one whose text names want best, then the nearest
// date; false when none or no clear one.
func pickLine(lines []bankLine, cands []int, date time.Time, want string) (int, bool) {
	switch len(cands) {
	case 0:
		return 0, false
	case 1:
		return cands[0], true
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := match.TextScore(want, lines[cands[i]].text), match.TextScore(want, lines[cands[j]].text)
		if a != b {
			return a > b
		}
		return match.DayDistance(date, lines[cands[i]].date) < match.DayDistance(date, lines[cands[j]].date)
	})
	x, y := lines[cands[0]], lines[cands[1]]
	if sa, sb := match.TextScore(want, x.text), match.TextScore(want, y.text); sa != sb {
		return cands[0], true
	}
	if match.DayDistance(date, x.date) != match.DayDistance(date, y.date) {
		return cands[0], true
	}
	return 0, false
}

// mfWords name the registrars and exchange platforms mutual-fund money moves through.
var mfWords = []string{"cams", "kfin", "kfintech", "karvy", "bse star", "bsestar", "bse limited", "bse ltd", "nse mfss",
	"nsemf", "mfss", "mutual fund", "mutualfund", " mf ", "-mf-", "/mf/", "mfcentral", "mf utilities", "mfu"}

type fundLine struct {
	id, owner, pool, clearing int64
	kind, label               string
	date                      time.Time
	paise                     int64
}

func matchFundLines(ctx context.Context, q db.Q, hh int64, lines []bankLine, used map[string]bool, res *FundsResult, now time.Time) error {
	rows, err := q.Query(ctx, `SELECT s.id, s.owner_member_id, s.pool_id, hp.clearing_account_id, s.kind, hp.label, s.trade_date, s.amount_paise
		FROM fund_settlement s JOIN holding_pool hp ON hp.id = s.pool_id
		WHERE s.household_id = $1 AND s.bank_entry_id IS NULL AND s.trade_date >= $2
		ORDER BY s.trade_date, s.id`, hh, istDay(now).Add(-fundsLookback-FundsWindowDays*24*time.Hour))
	if err != nil {
		return err
	}
	var fls []fundLine
	var f fundLine
	if _, err := pgx.ForEachRow(rows, []any{&f.id, &f.owner, &f.pool, &f.clearing, &f.kind, &f.label, &f.date, &f.paise},
		func() error { fls = append(fls, f); return nil }); err != nil {
		return err
	}
	for _, f := range fls {
		amc := strings.TrimSuffix(f.label, " folio")
		if i := strings.Index(amc, " folio "); i > 0 {
			amc = amc[:i]
		}
		amcWords := map[string]bool{}
		for t := range match.Tokens(amc) {
			if !genericAMCWords[t] && len(t) >= 3 {
				amcWords[t] = true
			}
		}
		var cands []int
		for i, b := range lines {
			if used[b.key()] || b.owner != f.owner || b.paise != f.paise || match.DayDistance(f.date, b.date) > FundsWindowDays {
				continue
			}
			if !namesFund(b.text, amcWords) {
				continue
			}
			cands = append(cands, i)
		}
		i, ok := pickLine(lines, cands, f.date, amc)
		if !ok {
			continue
		}
		narr := fmt.Sprintf("%s %s settled with the bank", amc, f.kind)
		entry, reclass, err := reclassify(ctx, q, hh, lines[i], f.clearing, narr, now)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE fund_settlement SET bank_entry_id = $2, reclass_entry_id = $3, matched_at = $4 WHERE id = $1`,
			f.id, entry, reclass, now); err != nil {
			return err
		}
		used[lines[i].key()] = true
		res.FundsMatched++
	}
	return nil
}

// genericAMCWords don't identify a fund house on their own.
var genericAMCWords = map[string]bool{"mutual": true, "fund": true, "funds": true, "asset": true, "management": true,
	"amc": true, "ltd": true, "limited": true, "pvt": true, "private": true, "company": true, "india": true, "the": true,
	"and": true, "investment": true, "investments": true, "trustee": true, "co": true}

// namesFund says whether a bank narration names the fund house (one of its distinctive words) or a
// registrar or platform mutual-fund money moves through.
func namesFund(text string, amcWords map[string]bool) bool {
	got := match.Tokens(text)
	for w := range amcWords {
		if got[w] {
			return true
		}
	}
	lower := " " + strings.ToLower(text) + " "
	for _, w := range mfWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

func istDay(t time.Time) time.Time {
	y, m, d := t.In(time.FixedZone("IST", 5*3600+1800)).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func rupeesText(paise int64) string { return "₹" + money.Format(abs64(paise)) }

// reportFunds opens inbox items for what is still unmatched past its grace, and resolves the ones
// that no longer are.
func reportFunds(ctx context.Context, q db.Q, hh int64, today time.Time, lines []bankLine, ambiguous map[string][]wallet, res *FundsResult) error {
	grace := today.AddDate(0, 0, -FundsGraceDays)
	since := today.Add(-reportLookback)
	open := func(it inbox.Item, counter *int) error {
		it.HouseholdID = hh
		opened, err := inbox.Open(ctx, q, it)
		if opened {
			*counter++
		}
		return err
	}

	// Payout emails with no bank credit.
	rows, err := q.Query(ctx, `SELECT p.id, p.member_id, p.broker, p.amount_paise, p.paid_on, COALESCE(p.bank_last4, '')
		FROM broker_payout p WHERE p.household_id = $1 AND p.paid_on < $2 AND p.paid_on >= $3
		  AND NOT EXISTS (SELECT 1 FROM broker_transfer t WHERE t.payout_id = p.id)`, hh, grace, since)
	if err != nil {
		return err
	}
	var ps []payout
	var p payout
	if _, err := pgx.ForEachRow(rows, []any{&p.id, &p.member, &p.broker, &p.paise, &p.paidOn, &p.last4},
		func() error { ps = append(ps, p); return nil }); err != nil {
		return err
	}
	for _, p := range ps {
		to := "your bank account"
		if p.last4 != "" {
			to = "the account ending " + p.last4
		}
		m := p.member
		if err := open(inbox.Item{MemberID: &m, Kind: "payout_unmatched", DedupeKey: fmt.Sprintf("payout:%d", p.id),
			Title: fmt.Sprintf("%s says it paid %s to %s on %s; no such credit is in the bank entries", p.broker,
				rupeesText(p.paise), to, p.paidOn.Format("2 Jan 2006")),
			Payload: map[string]any{"payout_id": p.id, "broker": p.broker, "amount_paise": p.paise,
				"paid_on": p.paidOn.Format("2006-01-02")}}, &res.PayoutItems); err != nil {
			return err
		}
	}

	// Broker credits no payout email announced, and entries that name a broker the household has
	// several accounts with.
	rows, err = q.Query(ctx, `SELECT t.entry_id, t.owner_member_id, r.institution, f.client_code, t.amount_paise, e.entry_date
		FROM broker_transfer t JOIN journal_entry e ON e.id = t.entry_id
		JOIN broker_funds f ON f.registry_id = t.funds_registry_id JOIN account_registry r ON r.id = f.registry_id
		WHERE t.household_id = $1 AND t.payout_id IS NULL AND t.amount_paise > 0 AND t.matched_by = 'name'
		  AND e.entry_date < $2 AND e.entry_date >= $3`, hh, grace, today.AddDate(0, 0, -60))
	if err != nil {
		return err
	}
	type credit struct {
		entry, owner int64
		inst, code   string
		paise        int64
		date         time.Time
	}
	var cs []credit
	var c credit
	if _, err := pgx.ForEachRow(rows, []any{&c.entry, &c.owner, &c.inst, &c.code, &c.paise, &c.date},
		func() error { cs = append(cs, c); return nil }); err != nil {
		return err
	}
	for _, c := range cs {
		o := c.owner
		if err := open(inbox.Item{MemberID: &o, Kind: "broker_txn_unmatched", DedupeKey: fmt.Sprintf("broker_txn:%d", c.entry),
			Title: fmt.Sprintf("%s from %s (%s) reached the bank on %s with no payout email", rupeesText(c.paise), c.inst, c.code,
				c.date.Format("2 Jan 2006")),
			Payload: map[string]any{"entry_id": c.entry, "reason": "no_payout_email", "amount_paise": c.paise,
				"date": c.date.Format("2006-01-02")}}, &res.BrokerTxnItems); err != nil {
			return err
		}
	}
	for _, b := range lines {
		hits, ok := ambiguous[b.key()]
		if !ok || b.entry == nil || !b.date.Before(grace) {
			continue
		}
		var names []string
		var regs []int64
		for _, w := range hits {
			names = append(names, w.institution+" "+w.code)
			regs = append(regs, w.reg)
		}
		o := b.owner
		dir := "to"
		if b.paise > 0 {
			dir = "from"
		}
		if err := open(inbox.Item{MemberID: &o, Kind: "broker_txn_unmatched", DedupeKey: fmt.Sprintf("broker_txn:%d", *b.entry),
			Title: fmt.Sprintf("%s %s a broker on %s: which account is it, %s?", rupeesText(b.paise), dir, b.date.Format("2 Jan 2006"),
				strings.Join(names, " or ")),
			Payload: map[string]any{"entry_id": *b.entry, "reason": "ambiguous", "funds_registry_ids": regs,
				"amount_paise": b.paise, "date": b.date.Format("2006-01-02")}}, &res.BrokerTxnItems); err != nil {
			return err
		}
	}

	// Mutual-fund lines with no bank entry, from when the owner's bank entries start.
	rows, err = q.Query(ctx, `SELECT s.id, s.owner_member_id, hp.label, s.kind, s.trade_date, s.amount_paise
		FROM fund_settlement s JOIN holding_pool hp ON hp.id = s.pool_id
		WHERE s.household_id = $1 AND s.bank_entry_id IS NULL AND s.trade_date < $2 AND s.trade_date >= $3
		  AND s.trade_date >= (SELECT min(e.entry_date) FROM journal_entry e JOIN posting p ON p.entry_id = e.id
		    JOIN account_registry r ON r.account_id = p.account_id
		    WHERE e.household_id = $1 AND r.kind = 'bank' AND r.legal_owner_member_id = s.owner_member_id)`, hh, grace, since)
	if err != nil {
		return err
	}
	var fls []fundLine
	var f fundLine
	if _, err := pgx.ForEachRow(rows, []any{&f.id, &f.owner, &f.label, &f.kind, &f.date, &f.paise},
		func() error { fls = append(fls, f); return nil }); err != nil {
		return err
	}
	for _, f := range fls {
		o := f.owner
		dir := "paid for"
		if f.paise > 0 {
			dir = "received from"
		}
		if err := open(inbox.Item{MemberID: &o, Kind: "mf_settlement_unmatched", DedupeKey: fmt.Sprintf("mf_settle:%d", f.id),
			Title: fmt.Sprintf("No bank entry for %s %s the %s in %s on %s", rupeesText(f.paise), dir, f.kind, f.label,
				f.date.Format("2 Jan 2006")),
			Payload: map[string]any{"fund_settlement_id": f.id, "kind": f.kind, "amount_paise": f.paise,
				"trade_date": f.date.Format("2006-01-02")}}, &res.MFItems); err != nil {
			return err
		}
	}

	// Funds statements against the funds account's balance on their date.
	n, err := checkFundsStatements(ctx, q, hh, since)
	if err != nil {
		return err
	}
	res.FundsMismatches += n

	tag, err := q.Exec(ctx, `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
		WHERE i.household_id = $1 AND i.status = 'open' AND (
		  (i.kind = 'payout_unmatched' AND EXISTS (SELECT 1 FROM broker_transfer t
		     WHERE t.payout_id = (i.payload->>'payout_id')::bigint))
		  OR (i.kind = 'broker_txn_unmatched' AND i.payload->>'reason' = 'no_payout_email' AND EXISTS (SELECT 1 FROM broker_transfer t
		     WHERE t.entry_id = (i.payload->>'entry_id')::bigint AND t.payout_id IS NOT NULL))
		  OR (i.kind = 'broker_txn_unmatched' AND i.payload->>'reason' = 'ambiguous' AND EXISTS (SELECT 1 FROM investment_settlement s
		     WHERE s.entry_id = (i.payload->>'entry_id')::bigint))
		  OR (i.kind = 'mf_settlement_unmatched' AND EXISTS (SELECT 1 FROM fund_settlement s
		     WHERE s.id = (i.payload->>'fund_settlement_id')::bigint AND s.bank_entry_id IS NOT NULL)))`, hh)
	if err != nil {
		return err
	}
	res.Resolved += int(tag.RowsAffected())
	return nil
}

// notesWaiting says whether contract notes the books may still lack are waiting to be read: a
// contract-note mail received up to a week after asOf (notes come the trade day or the next) that
// isn't imported yet (waiting for a reader or the backfill processor, locked, unreadable, or for an
// account). Until they are in, the funds account's balance can't be compared with the broker's.
func notesWaiting(ctx context.Context, q db.Q, hh int64, asOf time.Time) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM email_attachment a JOIN email_message m ON m.raw_event_id = a.raw_event_id
		JOIN raw_event r ON r.id = a.raw_event_id
		WHERE a.household_id = $1 AND a.status IN ('pending','locked','unreadable','unmatched')
		  AND r.received_at < $2::date + 8 AND (a.file_name ~* 'contract[[:space:]_-]*note|^CN_' OR m.subject ~* 'contract[[:space:]_-]*note'))`,
		hh, asOf).Scan(&ok)
	return ok, err
}

// fundsBalance is the funds account's balance at the end of a day: + the broker holds our money.
func fundsBalance(ctx context.Context, q db.Q, account int64, asOf time.Time) (int64, error) {
	var bal int64
	err := q.QueryRow(ctx, `SELECT COALESCE(sum(p.amount_paise), 0)::bigint FROM posting p JOIN journal_entry e ON e.id = p.entry_id
		WHERE p.account_id = $1 AND e.entry_date <= $2`, account, asOf).Scan(&bal)
	return bal, err
}

// checkFundsStatements opens a funds_mismatch item for each statement whose closing balance differs
// from the funds account's, and resolves the ones that now agree. It returns how many it opened.
func checkFundsStatements(ctx context.Context, q db.Q, hh int64, since time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT s.id, s.funds_registry_id, r.account_id, f.owner_member_id, r.institution, f.client_code,
		s.as_of, s.closing_paise
		FROM funds_statement s JOIN broker_funds f ON f.registry_id = s.funds_registry_id JOIN account_registry r ON r.id = f.registry_id
		WHERE s.household_id = $1 AND (s.as_of >= $2 OR EXISTS (SELECT 1 FROM inbox_item i WHERE i.household_id = s.household_id
		  AND i.status = 'open' AND i.dedupe_key = 'funds:' || s.funds_registry_id || ':' || to_char(s.as_of, 'YYYY-MM-DD')))
		ORDER BY s.as_of, s.id`, hh, since)
	if err != nil {
		return 0, err
	}
	type st struct {
		id, reg, acc, owner int64
		inst, code          string
		asOf                time.Time
		closing             int64
	}
	var sts []st
	var s st
	if _, err := pgx.ForEachRow(rows, []any{&s.id, &s.reg, &s.acc, &s.owner, &s.inst, &s.code, &s.asOf, &s.closing},
		func() error { sts = append(sts, s); return nil }); err != nil {
		return 0, err
	}
	// A gap a later statement of the same funds account still shows is that statement's question:
	// brokers send one a week, and a gap that runs through many of them is one card, not one per week
	// (prod had 91 open on 2026-12-16). Walk newest first, remembering which accounts already disagree.
	for i, j := 0, len(sts)-1; i < j; i, j = i+1, j-1 {
		sts[i], sts[j] = sts[j], sts[i]
	}
	laterGap := map[int64]bool{}
	opened := 0
	for _, s := range sts {
		ours, err := fundsBalance(ctx, q, s.acc, s.asOf)
		if err != nil {
			return 0, err
		}
		key := fmt.Sprintf("funds:%d:%s", s.reg, s.asOf.Format("2006-01-02"))
		waiting := false
		older := laterGap[s.reg]
		if ours != s.closing {
			laterGap[s.reg] = true
		}
		if ours != s.closing && !older {
			if waiting, err = notesWaiting(ctx, q, hh, s.asOf); err != nil {
				return 0, err
			}
		}
		// A balance that agrees, a gap a later statement still shows (asked there), or books still missing the contract notes that would move it: no
		// question (Kairav 2026-12-15, NJ settlement letters said ₹0 while the books held pay-ins whose
		// trades were still in unread contract notes). The next check asks once they are in.
		if ours == s.closing || waiting || older {
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
				WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open'`, hh, key); err != nil {
				return 0, err
			}
			continue
		}
		o := s.owner
		title := fmt.Sprintf("%s (%s) says your funds were %s on %s; the books say %s, %s apart", s.inst, s.code,
			signedRupees(s.closing), s.asOf.Format("2 Jan 2006"), signedRupees(ours), rupeesText(s.closing-ours))
		payload := map[string]any{"funds_statement_id": s.id, "funds_registry_id": s.reg, "as_of": s.asOf.Format("2006-01-02"),
			"statement_paise": s.closing, "books_paise": ours, "difference_paise": s.closing - ours}
		ok, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &o, Kind: "funds_mismatch", DedupeKey: key,
			Title: title, Payload: payload})
		if err != nil {
			return 0, err
		}
		if !ok {
			// Already asked: the books may have moved since (a fix, a late contract note), so the card
			// shows today's figures, not the ones from when it opened.
			pj, err := json.Marshal(payload)
			if err != nil {
				return 0, err
			}
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET title = $3, payload = $4
				WHERE household_id = $1 AND dedupe_key = $2 AND status = 'open' AND title <> $3`, hh, key, title, pj); err != nil {
				return 0, err
			}
		}
		if ok {
			opened++
		}
	}
	return opened, nil
}

// refreshFundsCards recomputes each open funds_mismatch card against today's books: retitled while
// the gap remains, resolved once the books agree. It returns how many it resolved.
func refreshFundsCards(ctx context.Context, q db.Q, hh int64) (int, error) {
	rows, err := q.Query(ctx, `SELECT i.id, s.id, s.funds_registry_id, r.account_id, r.institution, f.client_code, s.as_of, s.closing_paise
		FROM inbox_item i
		JOIN funds_statement s ON s.id = (i.payload->>'funds_statement_id')::bigint AND s.household_id = i.household_id
		JOIN broker_funds f ON f.registry_id = s.funds_registry_id JOIN account_registry r ON r.id = f.registry_id
		WHERE i.household_id = $1 AND i.kind = 'funds_mismatch' AND i.status = 'open'`, hh)
	if err != nil {
		return 0, err
	}
	type card struct {
		item, st, reg, acc int64
		inst, code         string
		asOf               time.Time
		closing            int64
	}
	var cs []card
	var c card
	if _, err := pgx.ForEachRow(rows, []any{&c.item, &c.st, &c.reg, &c.acc, &c.inst, &c.code, &c.asOf, &c.closing},
		func() error { cs = append(cs, c); return nil }); err != nil {
		return 0, err
	}
	resolved := 0
	for _, c := range cs {
		ours, err := fundsBalance(ctx, q, c.acc, c.asOf)
		if err != nil {
			return 0, err
		}
		if ours == c.closing {
			if _, err := q.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now() WHERE id = $1 AND status = 'open'`, c.item); err != nil {
				return 0, err
			}
			resolved++
			continue
		}
		title := fmt.Sprintf("%s (%s) says your funds were %s on %s; the books say %s, %s apart", c.inst, c.code,
			signedRupees(c.closing), c.asOf.Format("2 Jan 2006"), signedRupees(ours), rupeesText(c.closing-ours))
		pj, err := json.Marshal(map[string]any{"funds_statement_id": c.st, "funds_registry_id": c.reg, "as_of": c.asOf.Format("2006-01-02"),
			"statement_paise": c.closing, "books_paise": ours, "difference_paise": c.closing - ours})
		if err != nil {
			return 0, err
		}
		if _, err := q.Exec(ctx, `UPDATE inbox_item SET title = $2, payload = $3 WHERE id = $1 AND title <> $2`, c.item, title, pj); err != nil {
			return 0, err
		}
	}
	return resolved, nil
}

func signedRupees(p int64) string {
	if p < 0 {
		return "-" + rupeesText(p) + " (owed to the broker)"
	}
	return rupeesText(p)
}

// FundsStatementRequest records what a broker's funds statement says the funds account held.
type FundsStatementRequest struct {
	HouseholdID     int64
	ImporterID      int64
	FundsRegistryID int64 // the funds account (a broker_funds wallet)
	FileName        string
	Data            []byte // the statement file, for idempotency
	AsOf            time.Time
	ClosingPaise    int64 // + the broker holds our money
}

type FundsStatementResult struct {
	Account      string `json:"account"`
	AlreadyDone  bool   `json:"already_imported"`
	AsOf         string `json:"as_of"`
	ClosingPaise int64  `json:"statement_paise"`
	BooksPaise   int64  `json:"books_paise"`
	Mismatch     bool   `json:"mismatch"`
}

// ImportFundsStatement records a funds statement's closing balance and compares it with the funds
// account's balance on that date; a difference opens a funds_mismatch item (re-checked by every
// ReconcileFunds run, so it resolves once the missing entry arrives). Nothing is posted. q must be
// the system pool's transaction, after the caller has checked the importer may see the account.
func ImportFundsStatement(ctx context.Context, q db.Q, req FundsStatementRequest) (*FundsStatementResult, error) {
	res := &FundsStatementResult{AsOf: req.AsOf.Format("2006-01-02"), ClosingPaise: req.ClosingPaise}
	var acc int64
	err := q.QueryRow(ctx, `SELECT r.account_id, a.name FROM broker_funds f JOIN account_registry r ON r.id = f.registry_id
		JOIN account a ON a.id = r.account_id WHERE f.registry_id = $1 AND f.household_id = $2`,
		req.FundsRegistryID, req.HouseholdID).Scan(&acc, &res.Account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotVisible
	}
	if err != nil {
		return nil, err
	}
	if req.AsOf.IsZero() {
		return nil, fmt.Errorf("%w: the statement has no date", ErrBadDocument)
	}
	sum := sha256.Sum256(req.Data)
	ev, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, "pdf",
		fmt.Sprintf("funds-statement:%s:%d", hex.EncodeToString(sum[:]), req.FundsRegistryID),
		fmt.Sprintf("broker funds statement on %s", res.AsOf), "")
	if err != nil {
		return nil, err
	}
	if res.BooksPaise, err = fundsBalance(ctx, q, acc, req.AsOf); err != nil {
		return nil, err
	}
	res.Mismatch = res.BooksPaise != req.ClosingPaise
	if ev == 0 {
		res.AlreadyDone = true
		return res, nil
	}
	if _, err := q.Exec(ctx, `INSERT INTO funds_statement (household_id, funds_registry_id, raw_event_id, as_of, closing_paise)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (funds_registry_id, as_of) DO UPDATE SET closing_paise = EXCLUDED.closing_paise, raw_event_id = EXCLUDED.raw_event_id`,
		req.HouseholdID, req.FundsRegistryID, ev, req.AsOf, req.ClosingPaise); err != nil {
		return nil, err
	}
	_, err = checkFundsStatements(ctx, q, req.HouseholdID, req.AsOf)
	return res, err
}
