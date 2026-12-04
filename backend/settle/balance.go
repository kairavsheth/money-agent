package settle

import (
	"context"
	"sort"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Pool is the family pool's party id; members are their member ids.
const Pool int64 = 0

// Balance is one open balance: Debtor owes Creditor AmountPaise (always positive).
type Balance struct {
	Debtor      int64 `json:"debtor_member_id"`   // 0: the family pool
	Creditor    int64 `json:"creditor_member_id"` // 0: the family pool
	AmountPaise int64 `json:"amount_paise"`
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
}

type ledgerOf struct {
	owe   map[[2]int64]int64 // [debtor, creditor] -> paise
	allow map[[2]int64]int64
}

func (l *ledgerOf) add(debtor, creditor, amt int64) {
	if debtor == creditor || amt == 0 {
		return
	}
	l.owe[[2]int64{debtor, creditor}] += amt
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
//   - money moved from one owner's account to another's pays the receiver.
func Compute(ctx context.Context, q db.Q, hh int64) (Report, error) {
	l := ledgerOf{owe: map[[2]int64]int64{}, allow: map[[2]int64]int64{}}
	var rep Report
	rows, err := q.Query(ctx, `SELECT -p.amount_paise, r.legal_owner_member_id, r.is_family_account,
		a.spent_by_member_id, a.spent_for, a.spent_for_member_id, sp.mode
		FROM txn_attribution a
		JOIN account_registry r ON r.id = a.paid_from_registry_id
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
		if err := rows.Scan(&amt, &owner, &family, &by, &spentFor, &forMember, &mode); err != nil {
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
		if benefit == Pool {
			l.add(Pool, payer, amt)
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
			l.add(Pool, payer, amt) // nothing when the pool itself paid: family-covered
		default:
			l.add(benefit, payer, amt)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, err
	}

	// Transfers: paired statement lines and captures, and entries posted directly between two
	// household accounts.
	rows, err = q.Query(ctx, `SELECT t.amount_paise, fr.legal_owner_member_id, fr.is_family_account, tr.legal_owner_member_id, tr.is_family_account
		FROM household_transfer t
		JOIN account_registry fr ON fr.id = t.from_registry_id JOIN account_registry tr ON tr.id = t.to_registry_id
		WHERE t.household_id = $1
		UNION ALL
		SELECT po.amount_paise, fr.legal_owner_member_id, fr.is_family_account, tr.legal_owner_member_id, tr.is_family_account
		FROM journal_entry e
		JOIN posting po ON po.entry_id = e.id AND po.amount_paise > 0
		JOIN account_registry tr ON tr.account_id = po.account_id
		JOIN posting pf ON pf.entry_id = e.id AND pf.amount_paise = -po.amount_paise
		JOIN account_registry fr ON fr.account_id = pf.account_id
		WHERE e.household_id = $1 AND (SELECT count(*) FROM posting x WHERE x.entry_id = e.id) = 2
		  AND e.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM journal_entry rev WHERE rev.reverses_id = e.id)`, hh)
	if err != nil {
		return rep, err
	}
	for rows.Next() {
		var amt, from, to int64
		var fromFam, toFam bool
		if err := rows.Scan(&amt, &from, &fromFam, &to, &toFam); err != nil {
			rows.Close()
			return rep, err
		}
		if fromFam {
			from = Pool
		}
		if toFam {
			to = Pool
		}
		// The sender paid the receiver: the receiver owes that much more (or is owed that much less).
		l.add(to, from, amt)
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
			rep.Balances = append(rep.Balances, Balance{Debtor: a, Creditor: b, AmountPaise: net})
		case net < 0:
			rep.Balances = append(rep.Balances, Balance{Debtor: b, Creditor: a, AmountPaise: -net})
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

// For keeps only what concerns one member: their own balances and allowances, and the pool's when
// they are the admin.
func (r Report) For(member int64, admin bool) Report {
	out := Report{Balances: []Balance{}, Allowances: []Allowance{}, Unattributed: r.Unattributed}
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
	return out
}
