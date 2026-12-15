package drafts

import (
	"context"
	"net/mail"
	"regexp"
	"strings"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Where a draft goes and which mailbox it should leave from, from mail the household already got.
// To is only ever an address seen in that mail, never guessed: a no-reply or alerts sender leaves it
// empty and the member fills it in. From is the address the sender wrote to (with per-member aliases
// that is the alias the bank or shop knows), so the member picks that account in their mail app.

// Address is a draft's To and From.
type Address struct {
	To, From string
}

// noReply: senders nobody reads.
var noReply = regexp.MustCompile(`(?i)(no-?reply|do-?not-?reply|donotreply|noreply|alert|notif|mailer|bounce|otp|e?statement|` +
	`news|auto|confirm|track|shipment|ship-|update|order-?update|digest|marketing|promo|offers?$|deals?$|^ebill|^billing-noreply)`)

// helpful: senders that take replies.
var helpful = regexp.MustCompile(`(?i)(support|care|help|service|contact|feedback|grievance|hello|cs$|^cs[-.]?|customer)`)

// pick chooses To from senders (newest first): a helpful address over any other reply-able one.
func pick(senders []string) string {
	var any string
	for _, s := range senders {
		a, err := mail.ParseAddress(s)
		if err != nil {
			continue
		}
		local := strings.ToLower(a.Address)
		if i := strings.IndexByte(local, '@'); i > 0 {
			local = local[:i]
		}
		if noReply.MatchString(local) {
			continue
		}
		if helpful.MatchString(local) {
			return strings.ToLower(a.Address)
		}
		if any == "" {
			any = strings.ToLower(a.Address)
		}
	}
	return any
}

// first is the first address in an address list header.
func first(list string) string {
	as, err := mail.ParseAddressList(list)
	if err != nil || len(as) == 0 {
		a, err := mail.ParseAddress(list)
		if err != nil {
			return ""
		}
		return strings.ToLower(a.Address)
	}
	return strings.ToLower(as[0].Address)
}

// Words are the search words of a name: "HDFC Bank" -> hdfc (generic words dropped).
func Words(name string) []string {
	skip := map[string]bool{"bank": true, "ltd": true, "limited": true, "india": true, "pvt": true, "private": true,
		"the": true, "and": true, "card": true, "credit": true, "order": true, "store": true, "online": true, "services": true}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 3 && !skip[w] {
			out = append(out, w)
		}
	}
	return out
}

// aliasOrMailbox: the member's alias on the mailbox the mail reached (the address the sender knows
// them by), else the mailbox's own address.
const aliasOrMailbox = `COALESCE((SELECT a.address FROM gmail_alias a WHERE a.connection_id = e.gmail_connection_id
		  AND a.member_id = e.member_id AND NOT a.skip ORDER BY a.id LIMIT 1), e.envelope_to)`

// ForName finds addresses from the household's stored mail whose sender names any of words.
// member, when set, prefers mail that reached that member's mailbox.
func ForName(ctx context.Context, q db.Q, hh int64, member *int64, words []string) (Address, error) {
	if len(words) == 0 {
		return Address{}, nil
	}
	pats := make([]string, len(words))
	for i, w := range words {
		pats[i] = "%" + w + "%"
	}
	rows, err := q.Query(ctx, `SELECT COALESCE(NULLIF(e.header_from, ''), e.envelope_from), `+aliasOrMailbox+`
		FROM email_message e WHERE e.household_id = $1 AND lower(COALESCE(NULLIF(e.header_from, ''), e.envelope_from)) LIKE ANY($2)
		ORDER BY (e.member_id = $3) DESC, e.created_at DESC LIMIT 40`, hh, pats, member)
	if err != nil {
		return Address{}, err
	}
	return scan(rows)
}

// ForPurchase finds addresses from a purchase's own order, shipping and invoice emails.
func ForPurchase(ctx context.Context, q db.Q, purchaseID int64) (Address, error) {
	rows, err := q.Query(ctx, `SELECT COALESCE(NULLIF(e.header_from, ''), e.envelope_from), `+aliasOrMailbox+`
		FROM order_email o JOIN email_message e ON e.raw_event_id = o.raw_event_id
		WHERE o.purchase_id = $1 ORDER BY e.created_at DESC LIMIT 20`, purchaseID)
	if err != nil {
		return Address{}, err
	}
	return scan(rows)
}

type rowsLike interface {
	Next() bool
	Scan(...any) error
	Close()
	Err() error
}

func scan(rows rowsLike) (Address, error) {
	defer rows.Close()
	var senders []string
	var a Address
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return a, err
		}
		senders = append(senders, from)
		if a.From == "" {
			a.From = first(to)
		}
	}
	a.To = pick(senders)
	return a, rows.Err()
}

// Fill sets d's To and From from a (keeping any already set).
func (d *Draft) Fill(a Address) {
	if d.To == "" {
		d.To = a.To
	}
	if d.From == "" {
		d.From = a.From
	}
}
