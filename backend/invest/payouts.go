package invest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/booking"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/invest/brokermail"
	"github.com/kairavsheth/money-agent/backend/invest/contractnote"
	"github.com/kairavsheth/money-agent/backend/money"
	"github.com/kairavsheth/money-agent/backend/router"
)

// PayoutLLM reads a payout email the templates could not. It returns nil when the email announces
// no payout. An error wrapping router.ErrNeedsOwner means no model produced a valid reading; the
// email is not read again.
type PayoutLLM interface {
	ExtractPayout(ctx context.Context, householdID, rawEventID int64, sender, text string) (*brokermail.Payout, error)
}

// PayoutRouterLLM runs the email_extract task through the model router. Every value is x-literal
// (written in the email, checked by the router); the amount and date are parsed here, in code.
type PayoutRouterLLM struct {
	R *router.Router
}

const payoutSystem = `You read one email from a stock broker that may say it has paid the client's funds out to their bank
account (a withdrawal, a payout, or the monthly or quarterly settlement of the running account).
Account numbers are masked.
is_payout is true only when the email says a specific amount was or will be sent to the client's bank account.
Copy each field exactly as it is written in the email: amount (the amount paid out, digits as printed), date
(when it was paid or credited, as printed with its year), bank_account (the masked bank account number), broker
(the broker's name) and client_code (the client code or UCC). Use null for anything not printed. Never compute,
convert or guess a value. confidence is your probability, from 0 to 1, that every field is right.`

var payoutSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["is_payout", "amount", "date", "bank_account", "broker", "client_code", "confidence"],
  "properties": {
    "is_payout":    {"type": "boolean"},
    "amount":       {"type": ["string", "null"], "x-literal": "amount"},
    "date":         {"type": ["string", "null"], "x-literal": "date"},
    "bank_account": {"type": ["string", "null"], "x-literal": "text", "maxLength": 30},
    "broker":       {"type": ["string", "null"], "x-literal": "text", "maxLength": 80},
    "client_code":  {"type": ["string", "null"], "x-literal": "text", "maxLength": 20},
    "confidence":   {"type": "number", "minimum": 0, "maximum": 1}
  }
}`)

// PayoutOutput is the email_extract answer for a payout email.
type PayoutOutput struct {
	IsPayout    bool    `json:"is_payout"`
	Amount      *string `json:"amount"`
	Date        *string `json:"date"`
	BankAccount *string `json:"bank_account"`
	Broker      *string `json:"broker"`
	ClientCode  *string `json:"client_code"`
	Confidence  float64 `json:"confidence"`
}

// ExtractPayout implements PayoutLLM.
func (l *PayoutRouterLLM) ExtractPayout(ctx context.Context, hh, rawEventID int64, sender, text string) (*brokermail.Payout, error) {
	input := text
	if sender != "" {
		input = "From: " + sender + "\n" + text
	}
	res, err := l.R.Run(ctx, router.Call{HouseholdID: hh, Task: "email_extract", Subject: fmt.Sprintf("email:%d", rawEventID),
		System: payoutSystem, Input: input, Schema: payoutSchema})
	if err != nil {
		return nil, err
	}
	var o PayoutOutput
	if err := json.Unmarshal(res.Output, &o); err != nil {
		return nil, fmt.Errorf("email_extract output: %w", err)
	}
	return PayoutFromOutput(o, sender, input)
}

// PayoutFromOutput turns a validated model answer into a payout. The amount must be written in text
// (the router checks this too; the ledger never takes a model's number on trust).
func PayoutFromOutput(o PayoutOutput, sender, text string) (*brokermail.Payout, error) {
	s := func(p *string) string {
		if p == nil {
			return ""
		}
		return strings.TrimSpace(*p)
	}
	if !o.IsPayout || s(o.Amount) == "" {
		return nil, nil
	}
	paise, err := money.ParsePaise(s(o.Amount))
	if err != nil {
		return nil, fmt.Errorf("email_extract amount: %w", err)
	}
	if paise < 0 {
		paise = -paise
	}
	if paise == 0 || !strings.Contains(text, s(o.Amount)) {
		return nil, fmt.Errorf("email_extract: amount %s is not written in the email", s(o.Amount))
	}
	p := &brokermail.Payout{AmountPaise: paise, Template: "model", ClientCode: strings.ToUpper(s(o.ClientCode))}
	if d := booking.FindDate(s(o.Date)); d != nil {
		p.PaidOn = *d
	}
	if acc := digitsOf(s(o.BankAccount)); len(acc) >= 4 {
		p.BankLast4 = acc[len(acc)-4:]
	}
	p.Broker = brokerSlugOf(booking.SenderName(sender))
	if p.Broker == "" {
		p.Broker = brokerSlugOf(s(o.Broker))
	}
	return p, nil
}

func brokerSlugOf(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	return contractnote.BrokerSlug(name)
}

// PayoutStats is what one ReadPayoutEmails run did.
type PayoutStats struct {
	Checked int `json:"emails_checked"`
	Payouts int `json:"payouts"`
	ByModel int `json:"read_by_model"`
	Waiting int `json:"waiting_for_model"`
}

// payoutReadDays bounds how old an email may be to be read for a payout.
const payoutReadDays = 60

// ReadPayoutEmails reads the household's recent emails not yet looked at for broker payouts:
// templates first (brokermail), then, when llm is set, the email_extract task. Each email is read
// once; the model is called outside any transaction.
func ReadPayoutEmails(ctx context.Context, pool *pgxpool.Pool, hh int64, llm PayoutLLM, now time.Time, limit int) (PayoutStats, error) {
	var st PayoutStats
	rows, err := pool.Query(ctx, `SELECT m.raw_event_id, m.member_id, coalesce(nullif(m.header_from, ''), r.sender, ''),
		coalesce(m.subject, ''), r.body_redacted, coalesce(m.sent_at, r.received_at)
		FROM email_message m JOIN raw_event r ON r.id = m.raw_event_id
		WHERE m.household_id = $1 AND coalesce(m.sent_at, r.received_at) >= $2
		  AND NOT EXISTS (SELECT 1 FROM broker_email_check b WHERE b.raw_event_id = m.raw_event_id)
		ORDER BY m.created_at, m.raw_event_id LIMIT $3`, hh, now.AddDate(0, 0, -payoutReadDays), limit)
	if err != nil {
		return st, err
	}
	type mail struct {
		ev, member          int64
		from, subject, body string
		sent                time.Time
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (mail, error) {
		var m mail
		err := r.Scan(&m.ev, &m.member, &m.from, &m.subject, &m.body, &m.sent)
		return m, err
	})
	if err != nil {
		return st, err
	}
	ws, err := wallets(ctx, pool, hh)
	if err != nil {
		return st, err
	}
	for _, m := range list {
		st.Checked++
		outcome, readBy := "not_payout", "template"
		var p *brokermail.Payout
		known := false // the sender names a broker the household has a funds account with
		for _, w := range ws {
			if w.names(booking.SenderName(m.from) + " " + m.from) {
				known = true
			}
		}
		if brokermail.IsPayout(m.from, m.subject, m.body) || (known && brokermail.HasPayoutWords(m.body)) {
			p, err = brokermail.ParseKnownPayout(m.from, m.body)
			if err != nil {
				p, outcome = nil, "unreadable"
				if llm != nil {
					p, err = llm.ExtractPayout(ctx, hh, m.ev, m.from, m.body)
					readBy = "model"
					switch {
					case err != nil && !errors.Is(err, router.ErrNeedsOwner):
						st.Waiting++
						continue
					case err != nil:
						p, outcome = nil, "model_failed"
					case p != nil:
						st.ByModel++
					}
				}
			}
		}
		if p != nil && p.Broker == "" && p.ClientCode == "" {
			p, outcome = nil, "unreadable"
		}
		err := db.InTx(ctx, pool, func(tx pgx.Tx) error {
			if p != nil {
				outcome = "payout"
				on := p.PaidOn
				if on.IsZero() {
					on = istDay(m.sent)
				}
				var funds *int64
				if p.ClientCode != "" {
					var reg int64
					err := tx.QueryRow(ctx, `SELECT registry_id FROM broker_funds WHERE household_id = $1 AND upper(client_code) = upper($2)`,
						hh, p.ClientCode).Scan(&reg)
					if err == nil {
						funds = &reg
					} else if !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
				}
				var last4 *string
				if p.BankLast4 != "" {
					last4 = &p.BankLast4
				}
				if _, err := tx.Exec(ctx, `INSERT INTO broker_payout (household_id, member_id, raw_event_id, funds_registry_id, broker,
					client_code, amount_paise, paid_on, bank_last4, read_by) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
					ON CONFLICT (raw_event_id) DO NOTHING`,
					hh, m.member, m.ev, funds, p.Broker, p.ClientCode, p.AmountPaise, on, last4, readBy); err != nil {
					return err
				}
				st.Payouts++
			}
			_, err := tx.Exec(ctx, `INSERT INTO broker_email_check (raw_event_id, household_id, outcome) VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, m.ev, hh, outcome)
			return err
		})
		if err != nil {
			return st, err
		}
	}
	return st, nil
}
