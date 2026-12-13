package splitwise

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Settle-ups written to Splitwise. Like CreateExpense, these run only after the member tapped
// "Record in Splitwise" on an approval card that showed who paid whom and how much; nothing here is
// called by a model or a background job on its own.

// SettleUp is a payment between the member and one Splitwise friend.
type SettleUp struct {
	PayerID    int64 // who paid
	ReceiverID int64 // who was paid
	Receiver   string
	Paise      int64
	Date       time.Time
}

// Expense is the settle-up as Splitwise stores it: a payment the receiver "owes" in full.
func (s SettleUp) Expense() NewExpense {
	return NewExpense{Description: "Settle up", CostPaise: s.Paise, Date: s.Date, PayerID: s.PayerID, Payment: true,
		Shares: []Share{{UserID: s.ReceiverID, Name: s.Receiver, OwedPaise: s.Paise}}}
}

// Deleter can remove an expense (used only to undo a settle-up recorded from the app).
type Deleter interface {
	DeleteExpense(ctx context.Context, id int64) error
}

var (
	_ Deleter = (*Client)(nil)
	_ Deleter = (*ComposioAPI)(nil)
	_ Deleter = (*MCP)(nil)
)

// DeleteExpense through the REST API: POST /delete_expense/{id}.
func (c *Client) DeleteExpense(ctx context.Context, id int64) error {
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/delete_expense/%d", base, id), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("splitwise delete_expense: HTTP %d", resp.StatusCode)
	}
	var v any
	if err := decodeJSON(body, &v); err != nil {
		return err
	}
	return deleted(v, "splitwise delete_expense")
}

func (a *ComposioAPI) DeleteExpense(ctx context.Context, id int64) error {
	return deleteExpense(ctx, a, a.tools().DeleteExpense, id, composioLabel)
}

func (m *MCP) DeleteExpense(ctx context.Context, id int64) error {
	return deleteExpense(ctx, m, m.tools().DeleteExpense, id, "splitwise MCP")
}

// deleteExpense runs the toolkit's delete tool with the id under whichever name its schema declares.
func deleteExpense(ctx context.Context, r toolRunner, tool string, id int64, label string) error {
	if tool == "" {
		tool = ComposioTools.DeleteExpense
	}
	arg := "expense_id"
	if ok, err := r.accepts(ctx, tool, "id"); err != nil {
		return err
	} else if ok {
		if ok2, _ := r.accepts(ctx, tool, "expense_id"); !ok2 {
			arg = "id"
		}
	}
	p, err := r.run(ctx, tool, map[string]any{arg: id})
	if err != nil {
		return err
	}
	return deleted(p, label+" "+tool)
}

// deleted reads Splitwise's {"success": bool, "errors": {...}} answer.
func deleted(p any, label string) error {
	if v, ok := find(p, "errors", func(v any) bool { return true }); ok && !emptyErrors(v) {
		return fmt.Errorf("%s: Splitwise refused it: %v", label, truncate(fmt.Sprint(v), 300))
	}
	if v, ok := find(p, "success", func(v any) bool { _, ok := v.(bool); return ok }); ok && v == false {
		return fmt.Errorf("%s: Splitwise didn't delete it", label)
	}
	return nil
}

// Owed is one of the member's Splitwise people with the balance the books hold for them
// (positive: they owe the member).
type Owed struct {
	UserID       int64  `json:"splitwise_user_id"`
	Name         string `json:"name"`
	BalancePaise int64  `json:"balance_paise"`
}

// FriendBalances lists the member's Splitwise people and the balance with each, largest first.
func FriendBalances(ctx context.Context, q db.Q, member int64) ([]Owed, error) {
	rows, err := q.Query(ctx, `SELECT sp.splitwise_user_id, sp.name, COALESCE(SUM(p.amount_paise), 0)::bigint
		FROM splitwise_person sp LEFT JOIN posting p ON p.account_id = sp.account_id
		WHERE sp.member_id = $1 GROUP BY sp.splitwise_user_id, sp.name ORDER BY abs(COALESCE(SUM(p.amount_paise), 0)) DESC, sp.name`, member)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Owed])
}

// FindFriend picks the one friend a name means: an exact name, else a unique first-name match.
func FindFriend(fs []Owed, name string) (Owed, error) {
	n := norm(name)
	if n == "" {
		return Owed{}, fmt.Errorf("name the person")
	}
	var hit []Owed
	for _, f := range fs {
		if norm(f.Name) == n {
			return f, nil
		}
		if sameName(f.Name, name) || strings.HasPrefix(norm(f.Name), n+" ") {
			hit = append(hit, f)
		}
	}
	switch len(hit) {
	case 1:
		return hit[0], nil
	case 0:
		return Owed{}, fmt.Errorf("%s isn't one of your Splitwise friends", name)
	}
	names := make([]string, len(hit))
	for i, f := range hit {
		names[i] = f.Name
	}
	return Owed{}, fmt.Errorf("%q could be %s; use the full name", name, strings.Join(names, " or "))
}
