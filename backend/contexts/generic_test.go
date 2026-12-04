package contexts_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/ledger"
)

// statementTo is a debit known only from a statement line, already in a category.
func (e *env) statementTo(acct, category int64, day string, paise int64, narration string) int64 {
	e.t.Helper()
	var id int64
	e.sys(func(tx pgx.Tx) (err error) {
		id, err = ledger.Post(e.ctx, tx, ledger.Entry{HouseholdID: e.hh, Date: date(day), Narration: narration, CreatedBy: "system",
			Postings: []ledger.Posting{{AccountID: acct, Paise: -paise}, {AccountID: category, Paise: paise}}})
		return
	})
	return id
}

func (e *env) category(name string) int64 {
	e.t.Helper()
	var id int64
	e.sys(func(tx pgx.Tx) (err error) {
		id, err = ledger.EnsureAccount(e.ctx, tx, e.hh, name, "expense", nil)
		return
	})
	return id
}

func (e *env) tagAll() contexts.Tagged {
	e.t.Helper()
	var res contexts.Tagged
	e.sys(func(tx pgx.Tx) (err error) {
		res, err = contexts.TagActive(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	return res
}

// asked lists the entries in open context questions.
func (e *env) asked() []int64 {
	e.t.Helper()
	rows, err := e.d.Sys.Query(e.ctx, `SELECT (x->>'entry_id')::bigint FROM inbox_item i, jsonb_array_elements(i.payload->'entries') x
		WHERE i.kind = 'context_question' AND i.status = 'open' ORDER BY 1`)
	e.must(err)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	e.must(err)
	return ids
}

func (e *env) linkSplitwise(member, group, entry, paise int64, expenseID int, day string) {
	e.t.Helper()
	e.sys(func(tx pgx.Tx) error {
		var link int64
		if err := tx.QueryRow(e.ctx, `INSERT INTO splitwise_link (household_id, member_id, splitwise_expense_id, group_id, total_paise,
			my_share_paise, remote_updated_at, paid_share_paise, description, expense_date)
			VALUES ($1, $2, $3, $4, $5::bigint, $5::bigint / 4, now(), $5::bigint, 'Shared', $6) RETURNING id`, e.hh, member, expenseID, group, paise, day).Scan(&link); err != nil {
			return err
		}
		_, err := tx.Exec(e.ctx, `INSERT INTO splitwise_match (link_id, household_id, bank_entry_id, score, method)
			VALUES ($1, $2, $3, 0.95, 'auto')`, link, e.hh, entry)
		return err
	})
}

// A three-month kitchen renovation at home: no places. Vendor payments named by the member's terms
// are tagged, a vendor the member tags by hand is learned, spends in the linked category are asked
// about, and ordinary home spending is neither tagged nor asked about.
func TestRenovationTagging(t *testing.T) {
	e := setup(t)
	repairs := e.category("Expenses:Home:Repairs")
	reno := e.create(contexts.New{Kind: "project", Name: "Kitchen renovation", StartsOn: dp("2026-10-01"), EndsOn: dp("2026-12-31"),
		MemberIDs: []int64{e.kairav}, MatchTerms: []string{"tiles", "contractor"}, CategoryIDs: []int64{repairs},
		Status: "active", ProposedFrom: "manual"})

	tiles := e.statement(e.bankAcct, "2026-10-05", 4500000, "UPI SHARMA TILES AND SANITARY")
	contractor := e.captured(e.kairav, "2026-10-12", 2000000, "Ravi Contractor", "Pune", nil)
	woodcraft := e.captured(e.kairav, "2026-10-20", 800000, "Woodcraft Studio", "Pune", nil)
	hardware := e.statementTo(e.bankAcct, repairs, "2026-11-03", 120000, "UPI HARDWARE MART")
	bolts := e.capturedAs(e.kairav, "2026-11-05", 90000, "Bolt Depot", "Pune", nil, "Expenses:Home:Repairs")
	var home []int64
	for i, d := range []string{"2026-10-02", "2026-10-09", "2026-10-30", "2026-11-14", "2026-12-01"} {
		home = append(home, e.captured(e.kairav, d, int64(30000+i*100), "Corner Store", "Pune", nil))
	}
	home = append(home, e.statement(e.bankAcct, "2026-11-01", 3000000, "NEFT RENT NOV"),
		e.statement(e.bankAcct, "2026-11-15", 19900, "ACH STREAMING SUB"),
		e.captured(e.kairav, "2026-11-20", 400000, "Fuel Station", "Mumbai", nil),
		e.statement(e.bankAcct, "2026-12-02", 64000, "UPI FOODAPP ORDER"))

	e.tagAll()
	for name, id := range map[string]int64{"tiles": tiles, "contractor": contractor} {
		if c, by := e.tagOf(id); c != reno || by != "agent" {
			t.Errorf("%s payment: tagged %d by %q", name, c, by)
		}
	}
	for _, id := range append([]int64{woodcraft, hardware, bolts}, home...) {
		if c, _ := e.tagOf(id); c != 0 {
			t.Errorf("entry %d tagged to %d", id, c)
		}
	}
	if got := e.asked(); !slices.Equal(got, []int64{hardware, bolts}) {
		t.Errorf("asked about %v, want only the two linked-category spends %v", got, []int64{hardware, bolts})
	}
	var title string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT title FROM inbox_item WHERE kind = 'context_question' AND status = 'open'`).Scan(&title))
	if title != "Were these 2 payments part of Kitchen renovation?" {
		t.Errorf("question %q", title)
	}

	// The member tags the carpenter by hand: the payee is learned, so the next payment is tagged.
	e.sys(func(tx pgx.Tx) error {
		return contexts.TagEntries(e.ctx, tx, e.hh, e.kairav, reno, []int64{woodcraft}, e.now)
	})
	var c contexts.Context
	e.sys(func(tx pgx.Tx) (err error) {
		c, err = contexts.Get(e.ctx, tx, e.hh, e.kairav, reno, contexts.Today(e.now))
		return
	})
	if !slices.Contains(c.LearnedTerms, "woodcraft") || !slices.Contains(c.LearnedTerms, "name:woodcraftstudio") ||
		!slices.Equal(c.MatchTerms, []string{"tiles", "contractor"}) || !slices.Equal(c.CategoryIDs, []int64{repairs}) || c.Kind != "project" {
		t.Errorf("context: kind %s terms %v learned %v categories %v", c.Kind, c.MatchTerms, c.LearnedTerms, c.CategoryIDs)
	}
	again := e.captured(e.kairav, "2026-11-25", 650000, "Woodcraft Studio", "Pune", nil)
	more := e.captured(e.kairav, "2026-11-26", 31000, "Corner Store", "Pune", nil)
	e.tagAll()
	if c, by := e.tagOf(again); c != reno || by != "agent" {
		t.Errorf("learned payee: tagged %d by %q", c, by)
	}
	if c, by := e.tagOf(woodcraft); c != reno || by != "user" {
		t.Errorf("hand tag changed: %d %q", c, by)
	}
	if c, _ := e.tagOf(more); c != 0 || slices.Contains(e.asked(), more) {
		t.Error("an unrelated home spend was tagged or asked about")
	}
	// A "not part of this" on a term match holds.
	e.sys(func(tx pgx.Tx) error {
		return contexts.UntagEntries(e.ctx, tx, e.hh, e.kairav, reno, []int64{tiles}, e.now)
	})
	e.tagAll()
	if c, _ := e.tagOf(tiles); c != 0 {
		t.Error("agent re-tagged an entry the member removed")
	}
}

// A wedding at home with a Splitwise group and a budget: the group's items and the caterer are
// tagged, nothing else is tagged or asked about, and the budget alerts as for any context.
func TestWeddingWithSplitwise(t *testing.T) {
	e := setup(t)
	group := int64(8801)
	budget := int64(20000000) // ₹2,00,000
	wedding := e.create(contexts.New{Kind: "event", Name: "Cousin's wedding", StartsOn: dp("2026-12-01"), EndsOn: dp("2026-12-31"),
		MemberIDs: []int64{e.kairav}, SplitwiseGroupID: &group, MatchTerms: []string{"caterer"}, BudgetPaise: &budget,
		Status: "active", ProposedFrom: "manual"})

	venue := e.statement(e.bankAcct, "2026-12-05", 15000000, "NEFT BANQUET HALL")
	e.linkSplitwise(e.kairav, group, venue, 15000000, 9101, "2026-12-05")
	caterer := e.captured(e.kairav, "2026-12-06", 5000000, "Royal Caterer", "Pune", nil)
	var home []int64
	for i, d := range []string{"2026-12-02", "2026-12-07", "2026-12-10"} {
		home = append(home, e.captured(e.kairav, d, int64(25000+i*100), "Corner Store", "Pune", nil))
	}
	home = append(home, e.statement(e.bankAcct, "2026-12-08", 64000, "UPI FOODAPP ORDER"),
		e.captured(e.kairav, "2026-12-09", 300000, "Highway Dhaba", "Mumbai", nil))
	// Another group's item is not the wedding's.
	movie := e.statement(e.bankAcct, "2026-12-11", 90000, "UPI CINEPLEX")
	e.linkSplitwise(e.kairav, 8802, movie, 90000, 9102, "2026-12-11")
	home = append(home, movie)

	res := e.tagAll()
	for name, id := range map[string]int64{"venue": venue, "caterer": caterer} {
		if c, by := e.tagOf(id); c != wedding || by != "agent" {
			t.Errorf("%s: tagged %d by %q", name, c, by)
		}
	}
	for _, id := range home {
		if c, _ := e.tagOf(id); c != 0 {
			t.Errorf("home spend %d tagged to %d", id, c)
		}
	}
	if res.Asked != 0 || e.count(`SELECT count(*) FROM inbox_item WHERE kind = 'context_question'`) != 0 {
		t.Errorf("a home-city event asked about %d entries", res.Asked)
	}

	var n int
	e.sys(func(tx pgx.Tx) (err error) {
		n, err = contexts.CheckBudgets(e.ctx, tx, e.hh, contexts.Today(e.now))
		return
	})
	var title string
	e.must(e.d.Sys.QueryRow(e.ctx, `SELECT title FROM inbox_item WHERE kind = 'context_budget' AND status = 'open' AND member_id = $1`,
		e.kairav).Scan(&title))
	if n != 1 || !strings.HasPrefix(title, "Cousin's wedding: 100% spent, 11 days left (budget ") {
		t.Errorf("budget alert: %d %q", n, title)
	}
}

func TestCreateValidation(t *testing.T) {
	e := setup(t)
	repairs := e.category("Expenses:Home:Repairs")
	cases := []struct {
		name string
		n    contexts.New
		ok   bool
	}{
		{"other kind", contexts.New{Kind: "other", Name: "Flat", MemberIDs: []int64{e.kairav}, ProposedFrom: "manual"}, true},
		{"default kind", contexts.New{Name: "Something", MemberIDs: []int64{e.kairav}, ProposedFrom: "manual"}, true},
		{"unknown kind", contexts.New{Kind: "holiday", Name: "x", MemberIDs: []int64{e.kairav}}, false},
		{"short term", contexts.New{Name: "x", MemberIDs: []int64{e.kairav}, MatchTerms: []string{"a"}}, false},
		{"long term", contexts.New{Name: "x", MemberIDs: []int64{e.kairav}, MatchTerms: []string{strings.Repeat("t", 41)}}, false},
		{"bank account as category", contexts.New{Name: "x", MemberIDs: []int64{e.kairav}, CategoryIDs: []int64{e.bankAcct}}, false},
		{"category", contexts.New{Name: "Reno", MemberIDs: []int64{e.kairav}, CategoryIDs: []int64{repairs}, ProposedFrom: "manual"}, true},
	}
	for _, c := range cases {
		err := pgx.BeginFunc(e.ctx, e.d.Sys, func(tx pgx.Tx) error {
			_, _, err := contexts.Create(e.ctx, tx, e.hh, c.n)
			return err
		})
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if e.count(`SELECT count(*) FROM context WHERE name = 'Something' AND kind = 'other'`) != 1 {
		t.Error("a context without a kind is not 'other'")
	}
}
