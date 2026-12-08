// Package splitwise reads each member's Splitwise into the ledger. P0 is read-only: nothing is
// ever created, changed or deleted in Splitwise from here.
package splitwise

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const DefaultBaseURL = "https://secure.splitwise.com/api/v3.0"

type Client struct {
	BaseURL string
	Token   string // API key (Bearer)
	HTTP    *http.Client
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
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
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("splitwise %s: HTTP %d", path, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

type User struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

func (u User) Name() string {
	if u.LastName == "" {
		return u.FirstName
	}
	return u.FirstName + " " + u.LastName
}

func (c *Client) CurrentUser(ctx context.Context) (User, error) {
	var r struct {
		User User `json:"user"`
	}
	err := c.get(ctx, "/get_current_user", nil, &r)
	return r.User, err
}

type ExpenseUser struct {
	UserID     int64  `json:"user_id"`
	User       User   `json:"user"`
	PaidShare  string `json:"paid_share"`
	OwedShare  string `json:"owed_share"`
	NetBalance string `json:"net_balance"`
}

type Repayment struct {
	From   int64  `json:"from"`
	To     int64  `json:"to"`
	Amount string `json:"amount"`
}

type Expense struct {
	ID           int64         `json:"id"`
	GroupID      *int64        `json:"group_id"`
	Description  string        `json:"description"`
	Payment      bool          `json:"payment"`
	Cost         string        `json:"cost"`
	CurrencyCode string        `json:"currency_code"`
	Date         time.Time     `json:"date"`
	UpdatedAt    time.Time     `json:"updated_at"`
	DeletedAt    *time.Time    `json:"deleted_at"`
	Users        []ExpenseUser `json:"users"`
	Repayments   []Repayment   `json:"repayments"`
}

// Expenses pages through every expense updated after t (deleted ones included).
func (c *Client) Expenses(ctx context.Context, updatedAfter time.Time) ([]Expense, error) {
	const limit = 100
	var all []Expense
	for offset := 0; ; offset += limit {
		q := url.Values{"limit": {strconv.Itoa(limit)}, "offset": {strconv.Itoa(offset)}}
		if !updatedAfter.IsZero() {
			q.Set("updated_after", updatedAfter.UTC().Format(time.RFC3339))
		}
		var r struct {
			Expenses []Expense `json:"expenses"`
		}
		if err := c.get(ctx, "/get_expenses", q, &r); err != nil {
			return nil, err
		}
		all = append(all, r.Expenses...)
		if len(r.Expenses) < limit {
			return all, nil
		}
	}
}

type Friend struct {
	ID        int64    `json:"id"`
	FirstName string   `json:"first_name"`
	LastName  string   `json:"last_name"`
	Balance   []Amount `json:"balance"`
	// Groups splits the balance by group; group 0 is expenses outside any group.
	Groups []FriendGroup `json:"groups"`
}

// FriendGroup is a friend's balance with the member inside one group.
type FriendGroup struct {
	GroupID int64    `json:"group_id"`
	Balance []Amount `json:"balance"`
}

func (c *Client) Friends(ctx context.Context) ([]Friend, error) {
	var r struct {
		Friends []Friend `json:"friends"`
	}
	err := c.get(ctx, "/get_friends", nil, &r)
	return r.Friends, err
}

func (c *Client) Groups(ctx context.Context) ([]Group, error) {
	var r struct {
		Groups []Group `json:"groups"`
	}
	err := c.get(ctx, "/get_groups", nil, &r)
	return r.Groups, err
}
