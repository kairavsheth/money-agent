package settle

import (
	"context"
	"sort"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Pool is the family pool's party id; members are their member ids.
const Pool int64 = 0

// Balance is one open balance: Debtor owes Creditor AmountPaise (always positive). Lines are what
// adds up to it, oldest first.
type Balance struct {
	Debtor      int64  `json:"debtor_member_id"`   // 0: the family pool
	Creditor    int64  `json:"creditor_member_id"` // 0: the family pool
	AmountPaise int64  `json:"amount_paise"`
	Lines       []Line `json:"lines"`
}

// Line is one payment behind a balance, or a transfer between members still to be answered.
// AmountPaise is signed from the balance's side: positive adds to what the debtor owes, negative
// takes from it. For an unanswered transfer it is what the receiver would owe the sender.
type Line struct {
	Kind        string `json:"kind"` // spend (someone's spending on another's account), transfer, moved (an entry straight between two accounts)
	EntryID     int64  `json:"entry_id"`
	Date        string `json:"date"`
	Narration   string `json:"narration"`
	AmountPaise int64  `json:"amount_paise"`
	From        string `json:"from,omitempty"` // the account the money left
	To          string `json:"to,omitempty"`   // the account it reached, or what it was spent on
	FromMember  int64  `json:"from_member_id"` // 0: the family pool
	ToMember    int64  `json:"to_member_id"`
	TransferID  int64  `json:"transfer_id,omitempty"`
	Counts      string `json:"counts,omitempty"`  // a transfer: owed, support, family, none, or empty while unanswered
	Purpose     string `json:"purpose,omitempty"` // what a member said it was (settle.Purposes); empty for an older "owed"
	Note        string `json:"note,omitempty"`    // the member's own words with the answer
	SpentFor    string `json:"spent_for,omitempty"`
}

// Allowance is support given without a debt (the allowance policy).
type Allowance struct {
	Giver       int64 `json:"giver_member_id"` // 0: the family pool
	Receiver    int64 `json:"receiver_member_id"`
	AmountPaise int64 `json:"amount_paise"`
}

// Report is the household's balances.
type Report struct {
	Balances     []Balance   `json:"balances"`
	Allowances   []Allowance `json:"allowances"`
	Unattributed int         `json:"unattributed"` // debits whose spender or purpose isn't known yet
	// Unanswered: transfers between members nobody has said are owed or support yet. They count in
	// no balance until someone answers.
	Unanswered []Line `json:"unanswered"`
	// said: what members said earlier transfers from one member to another were, [from, to] ->
	// purposes oldest first, for the order of the answers offered next.
	said map[[2]int64][]string
}

// Suggest orders the answers to offer for an unanswered transfer (SuggestPurposes): this pair's
// earlier answers, then paying back when the sender owes the receiver.
func (r Report) Suggest(ln Line) []string {
	owes := false
	for _, b := range r.Balances {
		if b.Debtor == ln.FromMember && b.Creditor == ln.ToMember {
			owes = true
		}
	}
	return SuggestPurposes(r.said[[2]int64{ln.FromMember, ln.ToMember}], owes)
}

type ledgerOf struct {
	owe   map[[2]int64]int64 // [debtor, creditor] -> paise
	lines map[[2]int64][]Line
	allow map[[2]int64]int64
}

func (l *ledgerOf) add(debtor, creditor, amt int64, ln Line) {
	if debtor == creditor || amt == 0 {
		return
	}
	k := [2]int64{debtor, creditor}
	l.owe[k] += amt
	ln.AmountPaise = amt
	l.lines[k] = append(l.lines[k], ln)
}

// Compute derives balances from the three facts, the settlement policies and transfers between
// household accounts (spec, Family settlements):
//   - the payer is the account's legal owner, or the pool for a family account;
//   - the beneficiary is the member it was for, the pool for family spending, or the spender for a
//     shared (Splitwise) spend, whose other shares Splitwise tracks;
//   - spending for the family from a personal account: the pool owes the payer;
//   - a member spending for themselves on someone else's account follows the policy for (account,
//     member): reimburse = they owe the owner; allowance = no debt, counted as support; family = the
//     pool owes the owner. With no policy set, a family account is family-covered and any other
//     account is reimbursed;
//   - money moved from one member's account to another's counts as a member said (Purposes): a
//     loan or paying back (the receiver owes the sender); pocket money, a gift or support (no
//     debt, listed as support given); money for family expenses (the pool owes the sender, the
//     receiver owes the pool); their own money or something else (nothing). Until someone says, it
//     counts nowhere and is listed in Unanswered. Between one member's own accounts it is nothing.
func Compute(ctx context.Context, q db.Q, hh int64) (Report, error) {
	l := ledgerOf{owe: map[[2]int64]int64{}, lines: map[[2]int64][]Line{}, allow: map[[2]int64]int64{}}
	rep := Report{Unanswered: []Line{}, said: map[[2]int64][]string{}}
	rows, err := q.Query(ctx, `SELECT -p.amount_paise, r.legal_owner_member_id, r.is_family_account,
		a.spent_by_member_id, a.spent_for, a.spent_for_member_id, sp.mode,
		a.entry_id, e.entry_date::text, e.narration, ac.name
		FROM txn_attribution a
		JOIN account_registry r ON r.id = a.paid_from_registry_id
		JOIN account ac ON ac.id = r.account_id
		JOIN journal_entry e ON e.id = a.entry_id
		JOIN posting p ON p.entry_id = a.entry_id AND p.account_id = r.account_id
		LEFT JOIN settlement_policy sp ON sp.registry_id = r.id AND sp.member_id = a.spent_by_member_id
		WHERE a.household_id = $1
		  AND NOT EXISTS (SELECT 1 FROM household_transfer t WHERE a.entry_id IN (t.out_entry_id, t.in_entry_id))
		  AND NOT EXISTS (SELECT 1 FROM investment_settlement inv WHERE inv.entry_id = a.entry_id)
		  AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = a.entry_id)`, hh)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var amt, owner int64
		var family bool
		var by, forMember *int64
		var spentFor, mode *string
		var ln Line
		if err := rows.Scan(&amt, &owner, &family, &by, &spentFor, &forMember, &mode,
			&ln.EntryID, &ln.Date, &ln.Narration, &ln.From); err != nil {
			rows.Close()
			return rep, err
		}
		if by == nil || spentFor == nil {
			rep.Unattributed++
			continue
		}
		payer := owner
		if family {
			payer = Pool
		}
		var benefit int64
		switch *spentFor {
		case "family":
			benefit = Pool
		case "member":
			benefit = *by
			if forMember != nil {
				benefit = *forMember
			}
		default: // shared: the spender's share; Splitwise holds the rest
			benefit = *by
		}
		if benefit == payer {
			continue
		}
		ln.Kind, ln.SpentFor, ln.FromMember, ln.ToMember = "spend", *spentFor, payer, benefit
		if benefit == Pool {
			l.add(Pool, payer, amt, ln)
			continue
		}
		policy := "reimburse"
		if family {
			policy = "family"
		}
		if mode != nil {
			policy = *mode
		}
		switch policy {
		case "allowance":
			l.allow[[2]int64{payer, benefit}] += amt
		case "family":
			l.add(Pool, payer, amt, ln) // nothing when the pool itself paid: family-covered
		default:
			l.add(benefit, payer, amt, ln)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// Transfers: paired statement lines and captures (as a member said they count), and entries
	// posted directly between two household accounts (always counted).
	rows, err = q.Query(ctx, `SELECT t.id, 'transfer', t.out_entry_id, e.entry_date::text, e.narration, t.amount_paise,
		fr.legal_owner_member_id, fr.is_family_account, fa.name, tr.legal_owner_member_id, tr.is_family_account, ta.name,
		COALESCE(t.counts, ''), COALESCE(t.purpose, ''), COALESCE(t.counts_note, '')
		FROM household_transfer t JOIN journal_entry e ON e.id = t.out_entry_id
		JOIN account_registry fr ON fr.id = t.from_registry_id JOIN account fa ON fa.id = fr.account_id
		JOIN account_registry tr ON tr.id = t.to_registry_id JOIN account ta ON ta.id = tr.account_id
		WHERE t.household_id = $1
		UNION ALL
		SELECT 0, 'moved', e.id, e.entry_date::text, e.narration, po.amount_paise,
		fr.legal_owner_member_id, fr.is_family_account, fa.name, tr.legal_owner_member_id, tr.is_family_account, ta.name, 'owed', '', ''
		FROM journal_entry e
		JOIN posting po ON po.entry_id = e.id AND po.amount_paise > 0
		JOIN account_registry tr ON tr.account_id = po.account_id JOIN account ta ON ta.id = tr.account_id
		JOIN posting pf ON pf.entry_id = e.id AND pf.amount_paise = -po.amount_paise
		JOIN account_registry fr ON fr.account_id = pf.account_id JOIN account fa ON fa.id = fr.account_id
		WHERE e.household_id = $1 AND (SELECT count(*) FROM posting x WHERE x.entry_id = e.id) = 2
		  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)
		ORDER BY 4, 3`, hh)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var amt, from, to int64
		var fromFam, toFam bool
		var ln Line
		if err := rows.Scan(&ln.TransferID, &ln.Kind, &ln.EntryID, &ln.Date, &ln.Narration, &amt,
			&from, &fromFam, &ln.From, &to, &toFam, &ln.To, &ln.Counts, &ln.Purpose, &ln.Note); err != nil {
			rows.Close()
			return rep, err
		}
		if fromFam {
			from = Pool
		}
		if toFam {
			to = Pool
		}
		if from == to {
			continue
		}
		ln.FromMember, ln.ToMember = from, to
		if ln.Kind == "moved" {
			ln.Counts = ""
		}
		if ln.Kind == "transfer" && ln.Counts != "" {
			p := ln.Purpose
			if p == "" && ln.Counts == CountsOwed {
				p = "loan"
			}
			rep.said[[2]int64{from, to}] = append(rep.said[[2]int64{from, to}], p)
		}
		switch {
		case ln.Kind == "transfer" && ln.Counts == "":
			ln.AmountPaise = amt
			rep.Unanswered = append(rep.Unanswered, ln)
		case ln.Counts == CountsSupport:
			l.allow[[2]int64{from, to}] += amt
		case ln.Counts == CountsNone:
			// Their own money handed over, or something else: nobody owes it.
		case ln.Counts == CountsFamily:
			// Money to run the house: the sender funded the family pool and the receiver holds it until
			// spent on the family (which makes the pool owe them back).
			l.add(Pool, from, amt, ln)
			l.add(to, Pool, amt, ln)
		default:
			// The sender paid the receiver: the receiver owes that much more (or is owed that much less).
			l.add(to, from, amt, ln)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// Net each pair.
	seen := map[[2]int64]bool{}
	for k := range l.owe {
		a, b := k[0], k[1]
		if a > b {
			a, b = b, a
		}
		pair := [2]int64{a, b}
		if seen[pair] {
			continue
		}
		seen[pair] = true
		net := l.owe[[2]int64{a, b}] - l.owe[[2]int64{b, a}]
		switch {
		case net > 0:
			rep.Balances = append(rep.Balances, Balance{Debtor: a, Creditor: b, AmountPaise: net, Lines: l.linesOf(a, b)})
		case net < 0:
			rep.Balances = append(rep.Balances, Balance{Debtor: b, Creditor: a, AmountPaise: -net, Lines: l.linesOf(b, a)})
		}
	}
	for k, v := range l.allow {
		rep.Allowances = append(rep.Allowances, Allowance{Giver: k[0], Receiver: k[1], AmountPaise: v})
	}
	sort.Slice(rep.Balances, func(i, j int) bool {
		x, y := rep.Balances[i], rep.Balances[j]
		return x.Debtor < y.Debtor || (x.Debtor == y.Debtor && x.Creditor < y.Creditor)
	})
	sort.Slice(rep.Allowances, func(i, j int) bool {
		x, y := rep.Allowances[i], rep.Allowances[j]
		return x.Giver < y.Giver || (x.Giver == y.Giver && x.Receiver < y.Receiver)
	})
	if rep.Balances == nil {
		rep.Balances = []Balance{}
	}
	if rep.Allowances == nil {
		rep.Allowances = []Allowance{}
	}
	return rep, nil
}

// linesOf lists what adds up to debtor owing creditor: what made them owe (positive) and what went
// the other way (negative), oldest first.
func (l *ledgerOf) linesOf(debtor, creditor int64) []Line {
	out := append([]Line{}, l.lines[[2]int64{debtor, creditor}]...)
	for _, ln := range l.lines[[2]int64{creditor, debtor}] {
		ln.AmountPaise = -ln.AmountPaise
		out = append(out, ln)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].EntryID < out[j].EntryID
	})
	return out
}

// For keeps only what concerns one member: their own balances and allowances, and the pool's when
// they are the admin.
func (r Report) For(member int64, admin bool) Report {
	out := Report{Balances: []Balance{}, Allowances: []Allowance{}, Unattributed: r.Unattributed, Unanswered: []Line{}, said: r.said}
	mine := func(a, b int64) bool {
		return a == member || b == member || (admin && (a == Pool || b == Pool))
	}
	for _, b := range r.Balances {
		if mine(b.Debtor, b.Creditor) {
			out.Balances = append(out.Balances, b)
		}
	}
	for _, a := range r.Allowances {
		if mine(a.Giver, a.Receiver) {
			out.Allowances = append(out.Allowances, a)
		}
	}
	for _, ln := range r.Unanswered {
		if mine(ln.FromMember, ln.ToMember) {
			out.Unanswered = append(out.Unanswered, ln)
		}
	}
	return out
}
