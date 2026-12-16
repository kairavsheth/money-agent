package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/categorize"
	"github.com/kairavsheth/money-agent/backend/comments"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/splitwise"
)

// txnRoutes: comments on any transaction the member can see, and the editable view of a posted
// transaction that has no card of its own (a Splitwise expense): its category and budgets.
func (s *Server) txnRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /txn/{id}/comments", s.member(s.txnComments(false)))
	mux.HandleFunc("POST /txn/{id}/comments", s.member(s.addTxnComment(false)))
	mux.HandleFunc("GET /proposals/{id}/comments", s.member(s.txnComments(true)))
	mux.HandleFunc("POST /proposals/{id}/comments", s.member(s.addTxnComment(true)))
	mux.HandleFunc("DELETE /comments/{id}", s.member(s.deleteComment))
	mux.HandleFunc("GET /txn/{id}", s.member(s.txnView))
	mux.HandleFunc("POST /txn/{id}/category", s.member(s.txnCategory))
}

func commentErr(err error) error {
	switch {
	case errors.Is(err, comments.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, comments.ErrNotYours):
		return apiErr{403, err.Error()}
	case errors.Is(err, comments.ErrInvalid):
		return bad(err.Error())
	}
	return err
}

// canSee checks, as the member (row-level security), that the entry or proposal is theirs to see:
// a proposal they made or were asked about shows through its own row, else through its entry.
func canSee(ctx context.Context, tx pgx.Tx, s *Server, hh, id int64, proposal bool) error {
	var ok bool
	if !proposal {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entry WHERE id = $1)`, id).Scan(&ok); err != nil {
			return err
		}
	} else {
		var entry *int64
		err := s.Sys.QueryRow(ctx, `SELECT entry_id FROM txn_proposal WHERE id = $1 AND household_id = $2`, id, hh).Scan(&entry)
		if errors.Is(err, pgx.ErrNoRows) {
			return apiErr{404, "not found"}
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM txn_proposal WHERE id = $1)
			OR EXISTS (SELECT 1 FROM journal_entry WHERE id = $2)
			OR EXISTS (SELECT 1 FROM nudge n WHERE n.proposal_id = $1)`, id, entry).Scan(&ok); err != nil {
			return err
		}
	}
	if !ok {
		return apiErr{404, "not found"}
	}
	return nil
}

// openIfFamily runs see as the member; when it finds nothing, it opens the transaction to the whole
// family (db.OpenFamily) and runs it again. readOnly: the member sees it only that way, so it is
// someone else's payment to look at, not to change.
func openIfFamily(ctx context.Context, tx pgx.Tx, see func() error) (readOnly bool, err error) {
	err = see()
	var ae apiErr
	if !errors.As(err, &ae) || ae.status != 404 {
		return false, err
	}
	if err := db.OpenFamily(ctx, tx); err != nil {
		return false, err
	}
	return true, see()
}

func (s *Server) commentTarget(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request, proposal bool) (comments.Target, error) {
	id, err := pathID(r)
	if err != nil {
		return comments.Target{}, err
	}
	if err := canSee(ctx, tx, s, c.HouseholdID, id, proposal); err != nil {
		return comments.Target{}, err
	}
	var t comments.Target
	if proposal {
		t, err = comments.ForProposal(ctx, s.Sys, c.HouseholdID, id)
	} else {
		t, err = comments.ForEntry(ctx, s.Sys, c.HouseholdID, id)
	}
	return t, commentErr(err)
}

func (s *Server) txnComments(proposal bool) memberHandler {
	return func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
		t, err := s.commentTarget(ctx, tx, c, r, proposal)
		if err != nil {
			return 0, nil, err
		}
		list, err := comments.List(ctx, s.Sys, c.HouseholdID, c.MemberID, t)
		return 200, map[string]any{"comments": list}, err
	}
}

func (s *Server) addTxnComment(proposal bool) memberHandler {
	return func(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
		var req struct {
			Text string `json:"text"`
		}
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		t, err := s.commentTarget(ctx, tx, c, r, proposal)
		if err != nil {
			return 0, nil, err
		}
		var out comments.Comment
		err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) (err error) {
			out, err = comments.Add(ctx, stx, c.HouseholdID, c.MemberID, t, req.Text, s.now())
			return
		})
		return 201, out, commentErr(err)
	}
}

func (s *Server) deleteComment(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) error {
		return comments.Delete(ctx, stx, c.HouseholdID, c.MemberID, id, s.now())
	})
	return 200, map[string]any{"deleted": err == nil}, commentErr(err)
}

// TxnView is a posted transaction as its detail sheet shows it, with what can be changed there.
// A payment captured from a message has a card (proposal_id) that changes it instead.
type TxnView struct {
	EntryID       int64  `json:"entry_id"`
	ProposalID    *int64 `json:"proposal_id,omitempty"`
	Date          string `json:"date"`
	Narration     string `json:"narration"`
	AmountPaise   int64  `json:"amount_paise"`
	Category      string `json:"category,omitempty"`
	CategoryLabel string `json:"category_label,omitempty"`
	Splitwise     bool   `json:"splitwise"`
	SplitwiseNote string `json:"splitwise_note,omitempty"`
	// CanCategorise: the category can be set here (a Splitwise share someone else paid).
	CanCategorise   bool          `json:"can_categorise"`
	CategoryOptions []home.Option `json:"category_options"`
	// Budgets: active budgets it can be put in; ContextIDs: the ones it is in.
	Budgets    []home.Option `json:"budgets"`
	ContextIDs []int64       `json:"context_ids"`
	Comments   int           `json:"comments"`
}

func (s *Server) txnView(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	if err := canSee(ctx, tx, s, c.HouseholdID, id, false); err != nil {
		return 0, nil, err
	}
	v := TxnView{EntryID: id, CategoryOptions: []home.Option{}, Budgets: []home.Option{}, ContextIDs: []int64{}}
	t, err := comments.ForEntry(ctx, s.Sys, c.HouseholdID, id)
	if err != nil {
		return 0, nil, commentErr(err)
	}
	// The row as History shows it: the folded group, read as the member.
	var rawEvent *int64
	if err := tx.QueryRow(ctx, `SELECT e.entry_date::text, e.narration, e.raw_event_id FROM journal_entry e WHERE e.id = $1`, id).
		Scan(&v.Date, &v.Narration, &rawEvent); err != nil {
		return 0, nil, err
	}
	err = tx.QueryRow(ctx, `WITH g AS (SELECT id FROM journal_entry WHERE id = $1 OR ($2::bigint IS NOT NULL AND raw_event_id = $2)),
		p AS (SELECT a.name, a.kind, sum(p.amount_paise)::bigint AS amt FROM g JOIN posting p ON p.entry_id = g.id
		      JOIN account a ON a.id = p.account_id GROUP BY a.name, a.kind HAVING sum(p.amount_paise) <> 0)
		SELECT COALESCE((SELECT name FROM p WHERE kind IN ('expense','income') ORDER BY abs(amt) DESC, name LIMIT 1), ''),
		       COALESCE((SELECT sum(amt) FROM p WHERE amt > 0), 0)::bigint,
		       COALESCE((SELECT sum(amt) FROM p WHERE kind = 'expense'), 0)::bigint,
		       ARRAY(SELECT DISTINCT tc.context_id FROM g JOIN txn_context tc ON tc.entry_id = g.id ORDER BY 1)`,
		id, rawEvent).Scan(&v.Category, &v.AmountPaise, new(int64), &v.ContextIDs)
	if err != nil {
		return 0, nil, err
	}
	if v.Category != "" {
		v.CategoryLabel = categorize.Label(v.Category)
	}
	if err := s.Sys.QueryRow(ctx, `SELECT min(id) FROM txn_proposal WHERE household_id = $1 AND entry_id = ANY(
		SELECT id FROM journal_entry WHERE id = $2 OR ($3::bigint IS NOT NULL AND raw_event_id = $3))
		AND status IN ('confirmed','edited','auto_posted')`, c.HouseholdID, id, rawEvent).Scan(&v.ProposalID); err != nil {
		return 0, nil, err
	}
	link, err := splitwise.EntryLink(ctx, s.Sys, c.HouseholdID, id)
	switch {
	case err == nil:
		v.Splitwise = true
		var paid *int64
		var member int64
		if err := s.Sys.QueryRow(ctx, `SELECT paid_share_paise, member_id FROM splitwise_link WHERE id = $1`, link).Scan(&paid, &member); err != nil {
			return 0, nil, err
		}
		switch {
		case member != c.MemberID:
			v.SplitwiseNote = "Synced from another member's Splitwise; they can change its category"
		case paid != nil && *paid > 0:
			v.SplitwiseNote = "You paid for this one: its category is on your bank or card payment"
		default:
			v.CanCategorise = true
		}
	case errors.Is(err, splitwise.ErrNotSplitwise):
	default:
		return 0, nil, err
	}
	if v.Category != "" && !categorize.Pickable(v.Category) {
		v.CategoryLabel = "" // a holding account: not categorised yet
	}
	if v.CanCategorise {
		used, err := usedCategories(ctx, tx, c.HouseholdID)
		if err != nil {
			return 0, nil, err
		}
		// Most likely first: what the same Splitwise expense name was filed as before, then the
		// household's usual categories. The phone shows the first few and searches the rest.
		// Where each earlier one sits now (its category moves included), not where it was first posted.
		rows, err := s.Sys.Query(ctx, `SELECT a.name FROM journal_entry e CROSS JOIN LATERAL entry_lines(e.id) p JOIN account a ON a.id = p.account_id
			WHERE e.household_id = $1 AND e.narration = $2 AND e.id <> $3 AND a.kind = 'expense' AND p.amount_paise > 0
			GROUP BY a.name ORDER BY count(*) DESC, max(e.entry_date) DESC LIMIT 5`, c.HouseholdID, v.Narration, id)
		if err != nil {
			return 0, nil, err
		}
		before, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return 0, nil, err
		}
		seen := map[string]bool{"Expenses:Splitwise": true, "Expenses:Uncategorized": true}
		for _, name := range append(append([]string{v.Category}, before...), append(used, home.StarterSpend...)...) {
			if name == "" || seen[name] || !strings.HasPrefix(name, "Expenses:") || !categorize.Pickable(name) || len(v.CategoryOptions) >= 10 {
				continue
			}
			seen[name] = true
			v.CategoryOptions = append(v.CategoryOptions, home.Option{Key: name, Label: categorize.Label(name)})
		}
	}
	running, err := contexts.List(ctx, tx, c.HouseholdID, c.MemberID, "active", contexts.Today(s.now()))
	if err != nil {
		return 0, nil, err
	}
	for _, x := range running {
		v.Budgets = append(v.Budgets, home.Option{Key: strconv.FormatInt(x.ID, 10), Label: x.Name})
	}
	list, err := comments.List(ctx, s.Sys, c.HouseholdID, c.MemberID, t)
	if err != nil {
		return 0, nil, err
	}
	v.Comments = len(list)
	return 200, v, nil
}

var expenseCategory = regexp.MustCompile(`^Expenses(:[A-Z0-9][A-Za-z0-9-]*)+$`)

// txnCategory files the member's share of a Splitwise expense (entry id: any entry of its row)
// under an expense category.
func (s *Server) txnCategory(ctx context.Context, tx pgx.Tx, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Category string `json:"category"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	cat := strings.TrimSpace(req.Category)
	if !expenseCategory.MatchString(cat) || cat == "Expenses:Splitwise" {
		return 0, nil, bad("category must look like Expenses:Food:Dining")
	}
	if err := canSee(ctx, tx, s, c.HouseholdID, id, false); err != nil {
		return 0, nil, err
	}
	err = db.InTx(ctx, s.Sys, func(stx pgx.Tx) error {
		link, err := splitwise.EntryLink(ctx, stx, c.HouseholdID, id)
		if err != nil {
			return err
		}
		var member int64
		if err := stx.QueryRow(ctx, `SELECT member_id FROM splitwise_link WHERE id = $1`, link).Scan(&member); err != nil {
			return err
		}
		if member != c.MemberID {
			return apiErr{403, "only the member whose Splitwise this is can change its category"}
		}
		catID, err := ledger.EnsureAccount(ctx, stx, c.HouseholdID, cat, "expense", nil)
		if err != nil {
			return err
		}
		_, err = splitwise.SetCategory(ctx, stx, c.HouseholdID, link, catID)
		return err
	})
	switch {
	case errors.Is(err, splitwise.ErrNotSplitwise):
		return 0, nil, bad("only a Splitwise expense is filed here; a captured payment is changed on its card")
	case errors.Is(err, splitwise.ErrYouPaid):
		return 0, nil, apiErr{409, err.Error()}
	case err != nil:
		return 0, nil, err
	}
	return 200, map[string]any{"category": cat, "category_label": categorize.Label(cat), "done": "Filed as " + categorize.Label(cat)}, nil
}
