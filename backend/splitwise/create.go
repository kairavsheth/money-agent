package splitwise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Writing to Splitwise. The only write is creating an expense, and only after the member tapped
// "Add to Splitwise" on a draft that showed them the people and shares (money lane: AGENTS.md,
// splitwise module). Nothing here is ever called by the agent or a background job.

// NewExpense is an expense to add: the member paid Cost in full, and each share says what one
// person owes (the member's own share included under their Splitwise id). Shares sum to Cost.
type NewExpense struct {
	Description string
	CostPaise   int64
	Date        time.Time
	GroupID     int64 // 0: outside groups
	PayerID     int64 // the member's Splitwise user id
	Shares      []Share
	// Payment: a settle-up (PayerID paid the one person in Shares back), not a shared cost.
	Payment bool
}

// Share is what one Splitwise user owes on a new expense.
type Share struct {
	UserID    int64  `json:"splitwise_user_id"`
	Name      string `json:"name"`
	OwedPaise int64  `json:"owed_paise"`
}

// Creator is an API that can add an expense. It returns Splitwise's id for it.
type Creator interface {
	CreateExpense(ctx context.Context, x NewExpense) (int64, error)
}

var (
	_ Creator = (*Client)(nil)
	_ Creator = (*ComposioAPI)(nil)
	_ Creator = (*MCP)(nil)
)

// ErrCantWrite: this member's Splitwise connection can only read.
var ErrCantWrite = errors.New("this Splitwise connection can't add expenses")

// Validate checks the expense adds up before anything is sent.
func (x NewExpense) Validate() error {
	if x.CostPaise <= 0 {
		return fmt.Errorf("the amount must be more than zero")
	}
	if strings.TrimSpace(x.Description) == "" {
		return fmt.Errorf("the expense needs a description")
	}
	if x.PayerID == 0 {
		return fmt.Errorf("your Splitwise account isn't linked yet")
	}
	var sum int64
	seen := map[int64]bool{}
	others := 0
	for _, s := range x.Shares {
		if s.UserID == 0 {
			return fmt.Errorf("%s isn't one of your Splitwise friends", orName(s.Name))
		}
		if seen[s.UserID] {
			return fmt.Errorf("%s is in the split twice", orName(s.Name))
		}
		if s.OwedPaise < 0 {
			return fmt.Errorf("a share can't be negative")
		}
		seen[s.UserID] = true
		sum += s.OwedPaise
		if s.UserID != x.PayerID {
			others++
		}
	}
	if others == 0 {
		return fmt.Errorf("nobody else is in the split")
	}
	if sum != x.CostPaise {
		return fmt.Errorf("the shares add up to %s, not %s", Rupees(sum), Rupees(x.CostPaise))
	}
	return nil
}

func orName(s string) string {
	if strings.TrimSpace(s) == "" {
		return "Someone"
	}
	return s
}

// users is the expense's users with paid and owed shares: the payer paid it all.
func (x NewExpense) users() []map[string]any {
	var out []map[string]any
	payerIn := false
	for _, s := range x.Shares {
		paid := int64(0)
		if s.UserID == x.PayerID {
			paid, payerIn = x.CostPaise, true
		}
		out = append(out, map[string]any{"user_id": s.UserID, "paid_share": decimal(paid), "owed_share": decimal(s.OwedPaise)})
	}
	if !payerIn {
		out = append(out, map[string]any{"user_id": x.PayerID, "paid_share": decimal(x.CostPaise), "owed_share": "0.00"})
	}
	return out
}

// decimal is paise as Splitwise writes amounts: "1234.50".
func decimal(p int64) string {
	sign := ""
	if p < 0 {
		sign, p = "-", -p
	}
	return fmt.Sprintf("%s%d.%02d", sign, p/100, p%100)
}

// CreateExpense through the REST API (Pro accounts): POST /create_expense with the users flattened
// as users__0__user_id, users__0__paid_share, users__0__owed_share, ...
func (c *Client) CreateExpense(ctx context.Context, x NewExpense) (int64, error) {
	if err := x.Validate(); err != nil {
		return 0, err
	}
	form := url.Values{"cost": {decimal(x.CostPaise)}, "description": {x.Description}, "currency_code": {"INR"},
		"date": {x.Date.UTC().Format(time.RFC3339)}, "group_id": {strconv.FormatInt(x.GroupID, 10)}}
	if x.Payment {
		form.Set("payment", "true")
	}
	for i, u := range x.users() {
		for k, v := range u {
			form.Set(fmt.Sprintf("users__%d__%s", i, k), fmt.Sprint(v))
		}
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/create_expense", strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("splitwise create_expense: HTTP %d", resp.StatusCode)
	}
	var v any
	if err := decodeJSON(body, &v); err != nil {
		return 0, err
	}
	return createdID(v, "splitwise create_expense")
}

func (a *ComposioAPI) CreateExpense(ctx context.Context, x NewExpense) (int64, error) {
	return createExpense(ctx, a, a.tools().CreateExpense, x, composioLabel)
}

func (m *MCP) CreateExpense(ctx context.Context, x NewExpense) (int64, error) {
	return createExpense(ctx, m, m.tools().CreateExpense, x, "splitwise MCP")
}

// createExpense runs the toolkit's create tool. Composio's SPLITWISE_CREATE_EXPENSE takes either
// split_equally or users (never both); users is always sent, so uneven splits and a payer outside
// the group work the same way. The users go as a list of objects, or flattened (users__0__user_id,
// ...) when the tool's schema declares the flattened names instead, the way Splitwise's own API
// takes them.
func createExpense(ctx context.Context, r toolRunner, tool string, x NewExpense, label string) (int64, error) {
	if tool == "" {
		tool = ComposioTools.CreateExpense
	}
	if err := x.Validate(); err != nil {
		return 0, err
	}
	args := map[string]any{"cost": decimal(x.CostPaise), "description": x.Description, "currency_code": "INR",
		"date": x.Date.UTC().Format(time.RFC3339)}
	if x.Payment {
		args["payment"] = true
	}
	if x.GroupID != 0 {
		args["group_id"] = x.GroupID
	} else if ok, err := r.accepts(ctx, tool, "group_id"); err != nil {
		return 0, err
	} else if ok {
		args["group_id"] = 0
	}
	list, err := r.accepts(ctx, tool, "users")
	if err != nil {
		return 0, err
	}
	flat, err := r.accepts(ctx, tool, "users__0__user_id")
	if err != nil {
		return 0, err
	}
	users := x.users()
	if !list && flat {
		for i, u := range users {
			for k, v := range u {
				args[fmt.Sprintf("users__%d__%s", i, k)] = v
			}
		}
	} else {
		args["users"] = users
	}
	// Keep only arguments the schema declares (a schema that says nothing keeps them all).
	for k := range args {
		if strings.HasPrefix(k, "users__") || k == "users" || k == "cost" || k == "description" {
			continue
		}
		ok, err := r.accepts(ctx, tool, k)
		if err != nil {
			return 0, err
		}
		if !ok {
			delete(args, k)
		}
	}
	p, err := r.run(ctx, tool, args)
	if err != nil {
		return 0, err
	}
	return createdID(p, label+" "+tool)
}

// createdID reads the new expense's id from Splitwise's answer ({"expenses": [{"id": ...}],
// "errors": {...}}), wherever it sits in a tool result.
func createdID(p any, label string) (int64, error) {
	if v, ok := find(p, "errors", func(v any) bool { return true }); ok && !emptyErrors(v) {
		b, _ := json.Marshal(v)
		return 0, fmt.Errorf("%s: Splitwise refused it: %s", label, truncate(string(b), 300))
	}
	if v, ok := find(p, "expenses", isArray); ok {
		var es []struct {
			ID int64 `json:"id"`
		}
		if err := convert(v, &es); err == nil && len(es) > 0 && es[0].ID != 0 {
			return es[0].ID, nil
		}
	}
	if v, ok := find(p, "expense", func(v any) bool { _, ok := v.(map[string]any); return ok }); ok {
		var e struct {
			ID int64 `json:"id"`
		}
		if err := convert(v, &e); err == nil && e.ID != 0 {
			return e.ID, nil
		}
	}
	return 0, fmt.Errorf("%s: no expense id in the answer", label)
}

func emptyErrors(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case map[string]any:
		for _, e := range x {
			if !emptyErrors(e) {
				return false
			}
		}
		return true
	case []any:
		for _, e := range x {
			if !emptyErrors(e) {
				return false
			}
		}
		return true
	case string:
		return strings.TrimSpace(x) == ""
	}
	return false
}
