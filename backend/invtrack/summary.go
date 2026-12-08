package invtrack

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

type SIP struct {
	ID          int64   `json:"id"`
	Scheme      string  `json:"scheme"`
	FolioRef    string  `json:"folio_ref,omitempty"`
	AmountPaise *int64  `json:"amount_paise,omitempty"`
	DayOfMonth  *int    `json:"day_of_month,omitempty"`
	Status      string  `json:"status"`
	Source      string  `json:"source"`
	LastPaidOn  *string `json:"last_paid_on,omitempty"`
	NextDueOn   *string `json:"next_due_on,omitempty"`
	// Missed: instalments failed or missed in the last year.
	Missed int `json:"missed_last_year"`
}

type Dividend struct {
	ID         int64   `json:"id"`
	Company    string  `json:"company"`
	Status     string  `json:"status"` // expected, asked, received, missing, not_ours
	RecordDate *string `json:"record_date,omitempty"`
	PayDate    *string `json:"pay_date,omitempty"`
	PerShare   *string `json:"per_share,omitempty"`
	GrossPaise *int64  `json:"gross_paise,omitempty"`
	TDSPaise   *int64  `json:"tds_paise,omitempty"`
	NetPaise   *int64  `json:"net_paise,omitempty"`
	EntryID    *int64  `json:"entry_id,omitempty"`
}

type IPO struct {
	ID            int64   `json:"id"`
	Company       string  `json:"company"`
	Status        string  `json:"status"` // applied, allotted, not_allotted, released, withdrawn
	AppliedOn     string  `json:"applied_on"`
	BlockedPaise  *int64  `json:"blocked_paise,omitempty"`
	Shares        *int    `json:"shares_allotted,omitempty"`
	DebitedPaise  *int64  `json:"debited_paise,omitempty"`
	AllottedOn    *string `json:"allotted_on,omitempty"`
	ReleasedOn    *string `json:"released_on,omitempty"`
	StillBlocked  bool    `json:"still_blocked"`
	DebitEntryID  *int64  `json:"debit_entry_id,omitempty"`
	AccountEnding string  `json:"account_ending,omitempty"`
}

// Overview is the member's SIPs, a year's dividends and recent IPOs.
type Overview struct {
	SIPs               []SIP      `json:"sips"`
	SIPMonthlyPaise    int64      `json:"sip_monthly_paise"`
	Dividends          []Dividend `json:"dividends"`
	DividendGrossPaise int64      `json:"dividend_gross_paise"`
	DividendTDSPaise   int64      `json:"dividend_tds_paise"`
	IPOs               []IPO      `json:"ipos"`
}

func dstr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := ds(*t)
	return &s
}

// Load reads the member's own rows (q: their role, or the owner role with member given), dividends
// paid or due between from and to, IPOs of the last 180 days.
func Load(ctx context.Context, q db.Q, hh, member int64, from, to, today time.Time) (*Overview, error) {
	o := &Overview{SIPs: []SIP{}, Dividends: []Dividend{}, IPOs: []IPO{}}
	list, err := loadSIPs(ctx, q, hh, &member)
	if err != nil {
		return nil, err
	}
	for _, s := range list {
		o.SIPs = append(o.SIPs, SIP{ID: s.id, Scheme: sipName(s), FolioRef: s.folio, AmountPaise: s.amount, DayOfMonth: s.dom,
			Status: s.status, Source: s.source, LastPaidOn: dstr(s.lastPaid), NextDueOn: dstr(s.nextDue), Missed: s.missedRecently})
		if s.status == "active" && s.amount != nil {
			o.SIPMonthlyPaise += *s.amount
		}
	}
	rows, err := q.Query(ctx, `SELECT id, company, status, record_date, pay_date, per_share::text, gross_paise, tds_paise, net_paise, entry_id
		FROM dividend WHERE household_id = $1 AND member_id = $2 AND COALESCE(pay_date, record_date) BETWEEN $3 AND $4
		ORDER BY COALESCE(pay_date, record_date) DESC, id DESC`, hh, member, ds(from), ds(to))
	if err != nil {
		return nil, err
	}
	var d Dividend
	var rec, pay *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&d.ID, &d.Company, &d.Status, &rec, &pay, &d.PerShare, &d.GrossPaise, &d.TDSPaise, &d.NetPaise, &d.EntryID},
		func() error {
			x := d
			x.RecordDate, x.PayDate = dstr(rec), dstr(pay)
			if x.Status == "received" {
				if x.GrossPaise != nil {
					o.DividendGrossPaise += *x.GrossPaise
				}
				if x.TDSPaise != nil {
					o.DividendTDSPaise += *x.TDSPaise
				}
			}
			o.Dividends = append(o.Dividends, x)
			return nil
		}); err != nil {
		return nil, err
	}
	apps, err := loadIPOs(ctx, q, hh, &member)
	if err != nil {
		return nil, err
	}
	for _, a := range apps {
		if today.Sub(a.applied) > 180*24*time.Hour {
			continue
		}
		still := a.blocked != nil && a.releasedOn == nil && (a.status == "applied" || a.status == "not_allotted" ||
			a.status == "allotted" && (a.debited == nil || *a.debited < *a.blocked))
		o.IPOs = append(o.IPOs, IPO{ID: a.id, Company: a.company, Status: a.status, AppliedOn: ds(a.applied), BlockedPaise: a.blocked,
			Shares: a.shares, DebitedPaise: a.debited, AllottedOn: dstr(a.allottedOn), ReleasedOn: dstr(a.releasedOn), StillBlocked: still,
			DebitEntryID: a.debitEntry, AccountEnding: a.acctRef})
	}
	return o, nil
}
