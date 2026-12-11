package home

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// Blocks are what a card is drawn from: the phone has one renderer for Home, the transaction page
// and Ask, and draws a card as its title, its blocks in order, its actions and a reply bar. Blocks
// carry raw figures (paise, ISO dates); the phone formats them. A block type the phone doesn't know
// draws as a "This needs a newer app" strip, the rest of the card still shows.
//
// Display blocks:
//
//	text       Text (Tone: muted | warn | good)
//	bullets    Items[].Label, one line each
//	amounts    Items[]: Label + Paise (+ Tone), a figure per line
//	share_bar  TotalPaise paid, Items[]: who carries what (Label + Paise), the member's first
//	progress   Label, ValuePaise of TotalPaise
//	compare    Items[]: Label + Paise, drawn as bars against the largest
//	countdown  Label, Date (YYYY-MM-DD): "in 3 days", "today", "2 days ago"
//	facts      Items[]: Label + Value
//	rows       Items[]: Label + Paise + Date (+ EntryID: tap opens the transaction)
//	sparkline  Points (paise)
//	people     Items[].Label
//
// Editor blocks name a native picker; the server picks which ones a page shows and in what order:
//
//	payment        Txn: the payment as a question with its chips (TxnCardView)
//	category       EntryID: change its category
//	plan           EntryID: count it in a plan or budget
//	splitwise      EntryID: its Splitwise side (add, match, not split)
//	people         (with no Items) ProposalID: ask another member about it
//	split_amounts  ProposalID: who owes what
//	comments       EntryID / ProposalID
//	sources        where it came from (the sources trail)
//	pick_payment   Label asks which payment it was; Items are the payments (EntryID or ProposalID,
//	               Paise, Date); tapping one POSTs it to Path
type Block struct {
	Type       string      `json:"type"`
	Text       string      `json:"text,omitempty"`
	Label      string      `json:"label,omitempty"`
	Tone       string      `json:"tone,omitempty"`
	Items      []BlockItem `json:"items,omitempty"`
	ValuePaise int64       `json:"value_paise,omitempty"`
	TotalPaise int64       `json:"total_paise,omitempty"`
	Date       string      `json:"date,omitempty"`
	Points     []int64     `json:"points,omitempty"`
	Txn        *Txn        `json:"txn,omitempty"`
	EntryID    int64       `json:"entry_id,omitempty"`
	ProposalID int64       `json:"proposal_id,omitempty"`
	// Path: where a pick block sends the picked item ({"entry_id"} or {"proposal_id"}), with POST.
	Path string `json:"path,omitempty"`
}

type BlockItem struct {
	Label   string `json:"label"`
	Value   string `json:"value,omitempty"`
	Paise   *int64 `json:"paise,omitempty"`
	Tone    string `json:"tone,omitempty"`
	Date    string `json:"date,omitempty"`
	EntryID int64  `json:"entry_id,omitempty"`
	// ProposalID: an unanswered payment card (in a pick block).
	ProposalID int64 `json:"proposal_id,omitempty"`
}

// Paise is a BlockItem figure.
func Paise(label string, p int64) BlockItem { return BlockItem{Label: label, Paise: &p} }

// Card JSON: the body and the payment are sent as blocks, never as fields of their own.
func (c Card) MarshalJSON() ([]byte, error) {
	type wire struct {
		ID      string    `json:"id"`
		Kind    string    `json:"kind"`
		Tag     string    `json:"tag"`
		Title   string    `json:"title"`
		At      time.Time `json:"at"`
		Blocks  []Block   `json:"blocks"`
		Actions []Action  `json:"actions"`
		Reply   *Reply    `json:"reply,omitempty"`
		Why     string    `json:"why,omitempty"`
		Fixed   bool      `json:"fixed,omitempty"`
	}
	actions := c.Actions
	if actions == nil {
		actions = []Action{}
	}
	return json.Marshal(wire{ID: c.ID, Kind: c.Kind, Tag: c.Tag, Title: c.Title, At: c.At, Blocks: c.AllBlocks(), Actions: actions, Reply: c.Reply, Why: c.Why, Fixed: c.Fixed})
}

// AllBlocks is the card as the phone draws it: the payment first, then the body (its "• " lines as
// bullets), then the blocks the card's kind added.
func (c Card) AllBlocks() []Block {
	out := []Block{}
	if c.Txn != nil {
		out = append(out, Block{Type: "payment", Txn: c.Txn, ProposalID: c.Txn.ProposalID})
	}
	out = append(out, TextBlocks(c.Body)...)
	return append(out, c.Blocks...)
}

// TextBlocks turns a body into text blocks, its "• " lines into one bullets block.
func TextBlocks(body string) []Block {
	var out []Block
	var text []string
	var bullets []BlockItem
	flush := func() {
		if t := strings.TrimSpace(strings.Join(text, "\n")); t != "" {
			out = append(out, Block{Type: "text", Text: t})
		}
		text = nil
		if len(bullets) > 0 {
			out = append(out, Block{Type: "bullets", Items: bullets})
			bullets = nil
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if b, ok := strings.CutPrefix(strings.TrimSpace(line), "• "); ok {
			if len(text) > 0 {
				flush()
			}
			bullets = append(bullets, BlockItem{Label: b})
			continue
		}
		if len(bullets) > 0 {
			flush()
		}
		text = append(text, line)
	}
	flush()
	return out
}

// addBlocks gives a card the figures its payload holds: a due date counts down, a bill shows what
// is due and paid, a goal its progress, a request the amount.
func addBlocks(c *Card, kind string, p map[string]any) {
	switch kind {
	case "card_bill_due":
		if d := str(p["due_by"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Due", Date: d})
		}
		var items []BlockItem
		if v := int64(num(p["total_due_paise"])); v > 0 {
			items = append(items, Paise("Total due", v))
		}
		if v := int64(num(p["minimum_due_paise"])); v > 0 {
			items = append(items, Paise("Minimum", v))
		}
		if v := int64(num(p["paid_paise"])); v > 0 {
			items = append(items, BlockItem{Label: "Paid so far", Paise: &v, Tone: "good"})
		}
		if v := int64(num(p["interest_month_paise"])); v > 0 {
			items = append(items, BlockItem{Label: "Interest a month if left", Paise: &v, Tone: "warn"})
		}
		if len(items) > 0 {
			c.Blocks = append(c.Blocks, Block{Type: "amounts", Items: items})
		}
	case "bill_due", "deadline_due":
		if d := str(p["due_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Due", Date: d})
		}
	case "reward_points_expiring":
		if d := str(p["expires_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Points lapse", Date: d})
		}
		var items []BlockItem
		if v := num(p["expiring_points"]); v > 0 {
			items = append(items, BlockItem{Label: "Lapsing", Value: points(v)})
		}
		if v := num(p["balance_points"]); v > 0 {
			items = append(items, BlockItem{Label: "Balance", Value: points(v)})
		}
		if len(items) > 0 {
			c.Blocks = append(c.Blocks, Block{Type: "facts", Items: items})
		}
	case "goal_checkin":
		if t := int64(num(p["target_paise"])); t > 0 {
			c.Blocks = append(c.Blocks, Block{Type: "progress", Label: "Saved", ValuePaise: int64(num(p["saved_paise"])), TotalPaise: t})
		}
		if d := str(p["due_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Needed by", Date: d})
		}
	case "forecast_short":
		if due, ok := p["due"].([]any); ok {
			var rows []BlockItem
			for _, d := range due {
				m, _ := d.(map[string]any)
				v := int64(num(m["amount_paise"]))
				rows = append(rows, BlockItem{Label: str(m["label"]), Paise: &v, Date: str(m["on"])})
			}
			if len(rows) > 0 {
				c.Blocks = append(c.Blocks, Block{Type: "rows", Items: rows})
			}
		}
	case "bill_jump":
		if d := str(p["due_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Due", Date: d})
		}
		amountsOf(c, BlockItem{Label: "This bill", Paise: paiseOf(p, "amount_paise"), Tone: "warn"}, item("Usually", p, "previous_paise"))
	case "bill_missed":
		if d := str(p["due_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Was due", Date: d})
		}
		amountsOf(c, item("Expected", p, "expected_paise"))
	case "staff_payday":
		var cut, rec *int64
		if v := paiseOf(p, "leave_cut_paise"); v != nil {
			n := -*v
			cut = &n
		}
		if v := paiseOf(p, "recover_paise"); v != nil {
			n := -*v
			rec = &n
		}
		amountsOf(c, item("Salary", p, "salary_paise"),
			BlockItem{Label: "Leave cut", Paise: cut, Tone: "warn"},
			BlockItem{Label: "Advance back", Paise: rec},
			BlockItem{Label: "Bonus", Paise: paiseOf(p, "bonus_paise"), Tone: "good"},
			item("To pay", p, "net_paise"))
	case "staff_found":
		amountsOf(c, item("Monthly", p, "salary_paise"))
	case "staff_bonus", "splitwise_expected", "dividend_check":
		amountsOf(c, item("Amount", p, "amount_paise"))
	case "float_low":
		if t := int64(num(p["amount_paise"])); t > 0 {
			c.Blocks = append(c.Blocks, Block{Type: "progress", Label: "Left", ValuePaise: int64(num(p["left_paise"])), TotalPaise: t})
		}
	case "allowance_budget":
		if t := int64(num(p["budget_paise"])); t > 0 {
			c.Blocks = append(c.Blocks, Block{Type: "progress", Label: "Spent", ValuePaise: int64(num(p["spent_paise"])), TotalPaise: t})
		}
		if d := str(p["period_end"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Resets", Date: d})
		}
	case "sip_missed":
		if d := str(p["due_on"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Was due", Date: d})
		}
	case "dividend_missing":
		if d := str(p["pay_date"]); d != "" {
			c.Blocks = append(c.Blocks, Block{Type: "countdown", Label: "Was due", Date: d})
		}
	case "ipo_blocked":
		amountsOf(c, BlockItem{Label: "Blocked", Paise: paiseOf(p, "blocked_paise"), Tone: "warn"})
	case "ais_mismatch":
		amountsOf(c, item("Tax department (AIS)", p, "ais_paise"), item("Your books", p, "ours_paise"))
	case "money_request", "allowance_due", "settle_up":
		if v := int64(num(p["amount_paise"])); v > 0 {
			label := "Amount"
			if who := str(p["requester"]); who != "" {
				label = who
			} else if who := str(p["creditor_name"]); who != "" {
				label = "To " + who
			}
			c.Blocks = append(c.Blocks, Block{Type: "amounts", Items: []BlockItem{Paise(label, v)}})
		}
	}
}

// paiseOf reads a payload amount; nil when it is missing or zero.
func paiseOf(p map[string]any, key string) *int64 {
	v := int64(num(p[key]))
	if v == 0 {
		return nil
	}
	return &v
}

func item(label string, p map[string]any, key string) BlockItem {
	return BlockItem{Label: label, Paise: paiseOf(p, key)}
}

// amountsOf adds an amounts block of the items that have a figure (none: no block).
func amountsOf(c *Card, items ...BlockItem) {
	var keep []BlockItem
	for _, i := range items {
		if i.Paise != nil {
			keep = append(keep, i)
		}
	}
	if len(keep) > 0 {
		c.Blocks = append(c.Blocks, Block{Type: "amounts", Items: keep})
	}
}

func points(v float64) string {
	d := strconv.FormatInt(int64(v), 10)
	for i := len(d) - 3; i > 0; i -= 3 {
		d = d[:i] + "," + d[i:]
	}
	return d + " pts"
}

// Priority is the card kind's own place (lower first), before the ranker.
func (c Card) Priority() int { return c.rank }

// Amount is the money the card is about: the payment, else the first figure in its blocks.
func (c Card) Amount() int64 {
	if c.Txn != nil {
		return c.Txn.AmountPaise
	}
	for _, b := range c.Blocks {
		switch {
		case b.Type == "amounts" && len(b.Items) > 0 && b.Items[0].Paise != nil:
			return abs64(*b.Items[0].Paise)
		case b.Type == "progress":
			return abs64(b.TotalPaise - b.ValuePaise)
		case b.Type == "rows" && len(b.Items) > 0 && b.Items[0].Paise != nil:
			return abs64(*b.Items[0].Paise)
		}
	}
	return 0
}

// Due is the card's due date, from its countdown block.
func (c Card) Due() (time.Time, bool) {
	for _, b := range c.Blocks {
		if b.Type == "countdown" && b.Date != "" {
			if t, err := time.Parse("2006-01-02", b.Date); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// Sure is how likely a payment card's best answer is (its chips' p1).
func (c Card) Sure() (float64, bool) {
	if c.Txn != nil && c.Txn.Ask != nil {
		return c.Txn.Ask.P1, true
	}
	return 0, false
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
