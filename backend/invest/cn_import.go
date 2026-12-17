package invest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// ContractNoteRequest imports a parsed contract-note file into one demat account of the registry.
type ContractNoteRequest struct {
	HouseholdID int64
	ImporterID  int64
	RegistryID  int64 // the demat account; its legal owner owns the trades
	OwnerPAN    string
	FileName    string
	Data        []byte
	File        *contractnote.File
	IsPDF       bool
}

type ContractNoteResult struct {
	// BilledNew counts notes whose separately billed DP charges were booked by this call.
	BilledNew   int      `json:"dp_charges_booked,omitempty"`
	Account     string   `json:"account"`
	AlreadyDone bool     `json:"already_imported"`
	Notes       int      `json:"notes"`
	NotesNew    int      `json:"notes_new"`
	Duplicates  []string `json:"duplicate_contract_nos,omitempty"`
	TradesNew   int      `json:"trades_new"`
	Warnings    []string `json:"warnings,omitempty"`
}

// IssuesError carries the reconciliation problems that stop an import.
type IssuesError struct{ Issues []contractnote.Issue }

func (e *IssuesError) Error() string {
	var b strings.Builder
	b.WriteString("the contract note does not reconcile: ")
	for i, is := range e.Issues {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(is.String())
	}
	return b.String()
}

func (e *IssuesError) Unwrap() error { return ErrBadDocument }

// ImportContractNotes books each contract note of a file as one journal entry: buys into the demat
// account's holdings at cost (trade value plus the deductible charges that fall on them), sells out
// at sale value less their deductible charges, STT to an expense, and the net to the broker's
// clearing account. The realised gain of each sale is booked separately by Rebuild, from FIFO.
//
// Nothing is imported unless the file reconciles (contractnote.Reconcile: every figure adds up,
// every line a plain buy or sell). q must be the system pool's transaction, after the caller has
// checked the importer may see the registry account. Idempotent by file hash and by broker and
// contract number.
func ImportContractNotes(ctx context.Context, q db.Q, req ContractNoteRequest) (*ContractNoteResult, error) {
	f := req.File
	res := &ContractNoteResult{Warnings: append([]string(nil), f.Warnings...)}
	if issues := contractnote.Reconcile(f); len(issues) > 0 {
		return nil, &IssuesError{issues}
	}
	var accID, ownerID int64
	var kind, institution string
	var last4 *string
	err := q.QueryRow(ctx, `SELECT r.account_id, r.legal_owner_member_id, r.kind, r.institution, r.last4, a.name
		FROM account_registry r JOIN account a ON a.id = r.account_id WHERE r.id = $1 AND r.household_id = $2`,
		req.RegistryID, req.HouseholdID).Scan(&accID, &ownerID, &kind, &institution, &last4, &res.Account)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotVisible
	}
	if err != nil {
		return nil, err
	}
	if kind != "demat" {
		return nil, fmt.Errorf("%w: contract notes go to a demat account, not a %s account", ErrBadDocument, kind)
	}
	for _, n := range f.Notes {
		// A demat account registered from a depository statement carries its BO ID, not the
		// broker's client code; there the note's PAN, matching the owner's, vouches for it.
		if last4 != nil && n.ClientCode != "" && !strings.HasSuffix(digitsOf(n.ClientCode), *last4) &&
			!panFits(n.PAN, req.OwnerPAN) {
			return nil, fmt.Errorf("%w: contract note %s is for client code %s, not this account (ending %s)",
				ErrBadDocument, n.ContractNo, n.ClientCode, *last4)
		}
		if req.OwnerPAN != "" && n.PAN != "" && !strings.Contains(n.PAN, "*") && !strings.EqualFold(n.PAN, req.OwnerPAN) {
			return nil, fmt.Errorf("%w: contract note %s is for another PAN than the account's owner", ErrBadDocument, n.ContractNo)
		}
	}
	sum := sha256.Sum256(req.Data)
	fileSHA := hex.EncodeToString(sum[:])
	source := "csv"
	if req.IsPDF {
		source = "pdf"
	}
	fileEvent, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, source, "contract-note:"+fileSHA,
		fmt.Sprintf("contract notes from %s (%d notes)", f.Broker, len(f.Notes)), fileSHA)
	if err != nil {
		return nil, err
	}
	// A file read before still gets its DP charges page booked (an older reader skipped it).
	res.AlreadyDone = fileEvent == 0
	owner, err := ownerComponent(ctx, q, req.HouseholdID, ownerID)
	if err != nil {
		return nil, err
	}
	broker := f.Broker
	if broker == "" {
		broker = contractnote.BrokerSlug(institution)
	}
	var clientCode string
	for _, n := range f.Notes {
		if clientCode = strings.TrimSpace(n.ClientCode); clientCode != "" {
			break
		}
	}
	pool, err := dematPool(ctx, q, req.HouseholdID, req.RegistryID, ownerID, accID, institution, last4, broker, clientCode)
	if err != nil {
		return nil, err
	}
	chargeAcc := map[string]int64{}
	expense := func(kind string) (int64, error) {
		if id, ok := chargeAcc[kind]; ok {
			return id, nil
		}
		id, err := ownerAccount(ctx, q, req.HouseholdID, ownerID, "Expenses:Investments:"+owner+":"+chargeComponent(kind), "expense")
		chargeAcc[kind] = id
		return id, err
	}
	touched := map[key]bool{}
	for _, n := range f.Notes {
		if err := bookBilled(ctx, q, req, broker, owner, ownerID, pool.ClearingID, source, n, res); err != nil {
			return nil, err
		}
	}
	if res.AlreadyDone {
		return res, nil
	}
	for _, n := range f.Notes {
		res.Notes++
		var exists bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM contract_note WHERE household_id = $1 AND broker = $2 AND contract_no = $3)`,
			req.HouseholdID, broker, n.ContractNo).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			res.Duplicates = append(res.Duplicates, n.ContractNo)
			continue
		}
		split, err := contractnote.SplitCharges(n)
		if err != nil {
			return nil, fmt.Errorf("%w: contract note %s: %v", ErrBadDocument, n.ContractNo, err)
		}
		deductible := make([]int64, len(n.Trades))
		other := make([]int64, len(n.Trades))
		otherByKind := map[string]int64{}
		for ci, c := range n.Charges {
			for ti, p := range split[ci] {
				if c.Deductible {
					deductible[ti] += p
				} else {
					other[ti] += p
				}
			}
			if !c.Deductible {
				otherByKind[c.Kind] += c.Paise
			}
		}
		var postings []ledger.Posting
		var net int64 // what the note leaves owed to (-) or by (+) the broker, from our side
		for ti, t := range n.Trades {
			switch t.Side {
			case "buy":
				postings = append(postings, ledger.Posting{AccountID: pool.AccountID, Paise: t.Amount + deductible[ti],
					Memo: fmt.Sprintf("buy %d %s", t.Qty, t.Symbol)})
				net -= t.Amount + deductible[ti]
			case "sell":
				postings = append(postings, ledger.Posting{AccountID: pool.AccountID, Paise: -(t.Amount - deductible[ti]),
					Memo: fmt.Sprintf("sell %d %s", t.Qty, t.Symbol)})
				net += t.Amount - deductible[ti]
			}
		}
		for kind, p := range otherByKind {
			if p == 0 {
				continue
			}
			acc, err := expense(kind)
			if err != nil {
				return nil, err
			}
			postings = append(postings, ledger.Posting{AccountID: acc, Paise: p, Memo: kind})
			net -= p
		}
		if n.NetObligation != nil {
			diff := *n.NetObligation - net
			if abs64(diff) > roundingSlack(n.Trades) {
				return nil, fmt.Errorf("%w: contract note %s: the trades and charges come to %s, the note prints %s",
					ErrBadDocument, n.ContractNo, rupees(net), rupees(*n.NetObligation))
			}
			// Within rounding: the broker's printed figure is what moved, so the first trade absorbs
			// the paise and the clearing account carries the note's own net.
			if diff != 0 && len(n.Trades) > 0 {
				postings[0].Paise -= diff
				net += diff
			}
		}
		postings = append(postings, ledger.Posting{AccountID: pool.ClearingID, Paise: net})
		// Merge postings per account so a note with many lines stays readable.
		postings = mergePostings(postings)

		var obligation *int64 = n.Obligation
		var noteID int64
		if err := q.QueryRow(ctx, `INSERT INTO contract_note (household_id, owner_member_id, registry_id, raw_event_id, broker, client_code,
			contract_no, trade_date, obligation_paise, net_paise, imported_by_member_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
			req.HouseholdID, ownerID, req.RegistryID, fileEvent, broker, n.ClientCode, n.ContractNo, n.TradeDate, obligation, net,
			req.ImporterID).Scan(&noteID); err != nil {
			return nil, err
		}
		for _, c := range n.Charges {
			if _, err := q.Exec(ctx, `INSERT INTO contract_note_charge (contract_note_id, kind, name, paise, deductible)
				VALUES ($1, $2, $3, $4, $5)`, noteID, c.Kind, c.Name, c.Paise, c.Deductible); err != nil {
				return nil, err
			}
		}
		for ti, t := range n.Trades {
			name := t.SecurityName
			if name == "" {
				name = t.Symbol
			}
			spec := guessFacts(t.ISIN, name, true)
			spec.Symbol = t.Symbol
			instID, err := ensureInstrument(ctx, q, spec)
			if err != nil {
				return nil, err
			}
			id, err := insertTrade(ctx, q, tradeRow{HouseholdID: req.HouseholdID, OwnerID: ownerID, PoolID: pool.ID, InstrumentID: instID,
				Side: t.Side, Date: n.TradeDate, Seq: ti, Qty: new(big.Rat).SetInt64(t.Qty), Gross: t.Amount,
				Deductible: deductible[ti], Other: other[ti], Source: "contract_note", ContractNoteID: &noteID, RawEventID: &fileEvent,
				DedupeKey: fmt.Sprintf("cn|%s|%s|%d", broker, n.ContractNo, ti)})
			if err != nil {
				return nil, err
			}
			if id != 0 {
				res.TradesNew++
				touched[key{pool.ID, instID}] = true
			}
		}
		entryID, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: n.TradeDate, RawEventID: &fileEvent,
			CreatedBy: "system", Narration: fmt.Sprintf("Contract note %s (%s)", n.ContractNo, broker), Postings: postings})
		if err != nil {
			return nil, fmt.Errorf("contract note %s: %w", n.ContractNo, err)
		}
		if _, err := q.Exec(ctx, `UPDATE contract_note SET entry_id = $2 WHERE id = $1`, noteID, entryID); err != nil {
			return nil, err
		}
		res.NotesNew++
	}
	return res, rebuildAll(ctx, q, touched)
}

// dematPool is the holding pool of one demat account of the registry, created on first use.
// dematPool is a demat account's holding pool. Its net (what notes leave owed to or by the broker)
// posts to the broker's funds account for the client code (see fundsAccount), never to the bank.
func dematPool(ctx context.Context, q db.Q, hh, regID, ownerID, accID int64, institution string, last4 *string, broker, clientCode string) (*Pool, error) {
	funds, err := fundsAccount(ctx, q, hh, regID, ownerID, institution, last4, broker, clientCode)
	if err != nil {
		return nil, err
	}
	label := strings.TrimSpace(institution + " demat")
	if last4 != nil {
		label += " " + *last4
	}
	return ensurePool(ctx, q, poolSpec{HouseholdID: hh, OwnerID: ownerID, Kind: "demat",
		Key: fmt.Sprintf("registry:%d", regID), Label: label, RegistryID: &regID, AccountID: accID, ClearingID: funds.AccountID})
}

func mergePostings(ps []ledger.Posting) []ledger.Posting {
	idx := map[int64]int{}
	var out []ledger.Posting
	for _, p := range ps {
		if i, ok := idx[p.AccountID]; ok {
			out[i].Paise += p.Paise
			if p.Memo != "" && len(out[i].Memo) < 200 {
				out[i].Memo += "; " + p.Memo
			}
			continue
		}
		idx[p.AccountID] = len(out)
		out = append(out, p)
	}
	keep := out[:0]
	for _, p := range out {
		if p.Paise != 0 {
			keep = append(keep, p)
		}
	}
	return keep
}

func chargeComponent(kind string) string {
	switch kind {
	case "stt":
		return "STT"
	case "":
		return "Other-Charges"
	}
	return ledger.Component(kind)
}

// panFits compares a PAN as printed, possibly masked ("AB******9X"), with the owner's full PAN.
func panFits(printed, full string) bool {
	printed, full = strings.ToUpper(strings.TrimSpace(printed)), strings.ToUpper(strings.TrimSpace(full))
	if printed == "" || len(printed) != len(full) || strings.Count(printed, "*") > 6 {
		return false
	}
	for i := range printed {
		if printed[i] != '*' && printed[i] != full[i] {
			return false
		}
	}
	return true
}

// roundingSlack is how far, in paise, a note's printed net may sit from its trades and charges:
// 5 paise, plus half a paisa per unit for each trade whose price is printed to two decimals (the
// trade value is quantity x printed price, so a price rounded to the paisa drifts with quantity).
func roundingSlack(trades []contractnote.Trade) int64 {
	slack := int64(5)
	for _, t := range trades {
		if t.Rate%100 == 0 {
			slack += (t.Qty + 1) / 2
		}
	}
	return slack
}

func digitsOf(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// bookBilled books a note's separately billed charges (Groww's DP charges page): the broker takes
// them from the funds account outside the note's net, so they move from the funds account to
// Expenses:Investments:<owner>:DP-Charges. Once per broker and contract number, whichever file
// brings the page.
func bookBilled(ctx context.Context, q db.Q, req ContractNoteRequest, broker, owner string, ownerID, funds int64, source string,
	n contractnote.Note, res *ContractNoteResult) error {
	var total int64
	for _, c := range n.Billed {
		total += c.Paise
	}
	if total == 0 {
		return nil
	}
	ev, err := insertEvent(ctx, q, req.HouseholdID, req.ImporterID, source, "contract-note-dp:"+broker+":"+n.ContractNo,
		fmt.Sprintf("DP charges on contract note %s (%s)", n.ContractNo, broker), "")
	if err != nil || ev == 0 {
		return err
	}
	acc, err := ownerAccount(ctx, q, req.HouseholdID, ownerID, "Expenses:Investments:"+owner+":DP-Charges", "expense")
	if err != nil {
		return err
	}
	if _, err := ledger.Post(ctx, q, ledger.Entry{HouseholdID: req.HouseholdID, Date: n.TradeDate, RawEventID: &ev, CreatedBy: "system",
		Narration: fmt.Sprintf("DP charges, contract note %s (%s)", n.ContractNo, broker),
		Postings:  []ledger.Posting{{AccountID: acc, Paise: total, Memo: "DP charges"}, {AccountID: funds, Paise: -total}}}); err != nil {
		return fmt.Errorf("DP charges on contract note %s: %w", n.ContractNo, err)
	}
	res.BilledNew++
	return nil
}
