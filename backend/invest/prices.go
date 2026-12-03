package invest

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Unit prices (migration 032, instrument_price) are market data for planning: a fund's NAV from a
// CAS or from AMFI's daily file, or a price the owner enters. They never enter the ledger, which
// stays at cost.

// RecordPrice stores a unit price in paise (a decimal string). A second price from the same source
// for the same day replaces nothing: the first one recorded stands.
func RecordPrice(ctx context.Context, q db.Q, instrumentID int64, asOf time.Time, source, paise string) error {
	if r, ok := new(big.Rat).SetString(paise); !ok || r.Sign() <= 0 {
		return fmt.Errorf("%w: price %q is not a positive number", ErrBadDocument, paise)
	}
	_, err := q.Exec(ctx, `INSERT INTO instrument_price (instrument_id, as_of, source, price_paise)
		VALUES ($1, $2, $3, $4::numeric) ON CONFLICT DO NOTHING`, instrumentID, asOf, source, paise)
	return err
}

// SetPrice records the owner's price for an instrument by ISIN.
func SetPrice(ctx context.Context, q db.Q, isin string, asOf time.Time, paise string) error {
	var id int64
	if err := q.QueryRow(ctx, `SELECT id FROM instrument WHERE isin = $1`, isin).Scan(&id); err != nil {
		return fmt.Errorf("%w: no instrument with ISIN %s", ErrBadDocument, isin)
	}
	_, err := q.Exec(ctx, `INSERT INTO instrument_price (instrument_id, as_of, source, price_paise)
		VALUES ($1, $2, 'manual', $3::numeric) ON CONFLICT (instrument_id, as_of, source) DO UPDATE SET price_paise = EXCLUDED.price_paise,
		recorded_at = now()`, id, asOf, paise)
	return err
}

// NAVPaise turns a NAV in rupees x 10^4 (as cas.Scheme carries it) into paise, as a decimal.
func NAVPaise(nav int64) string {
	return QtyText(new(big.Rat).SetFrac64(nav, 100))
}

// AMFINAV is one scheme's line of AMFI's NAVAll.txt.
type AMFINAV struct {
	SchemeCode string
	ISINs      []string // growth / payout and reinvestment ISINs share a NAV
	NAV        string   // rupees, as printed
	Date       time.Time
}

// ParseAMFI reads AMFI's NAVAll.txt: semicolon-separated "Scheme Code;ISIN Div Payout/ISIN
// Growth;ISIN Div Reinvestment;Scheme Name;Net Asset Value;Date", with section headings between.
// Lines that do not have that shape (headings, "N.A." NAVs) are skipped.
func ParseAMFI(r io.Reader) ([]AMFINAV, error) {
	var out []AMFINAV
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ";")
		if len(f) != 6 {
			continue
		}
		nav := strings.TrimSpace(f[4])
		if v, ok := new(big.Rat).SetString(nav); !ok || v.Sign() <= 0 {
			continue
		}
		d, err := time.Parse("02-Jan-2006", strings.TrimSpace(f[5]))
		if err != nil {
			continue
		}
		x := AMFINAV{SchemeCode: strings.TrimSpace(f[0]), NAV: nav, Date: d}
		for _, i := range f[1:3] {
			if i = strings.TrimSpace(i); isISIN(i) {
				x.ISINs = append(x.ISINs, i)
			}
		}
		if len(x.ISINs) > 0 {
			out = append(out, x)
		}
	}
	return out, sc.Err()
}

// AMFIURL is where AMFI publishes every scheme's latest NAV, once each business day.
const AMFIURL = "https://www.amfiindia.com/spages/NAVAll.txt"

// FetchAMFI downloads NAVAll.txt.
func FetchAMFI(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("AMFI NAV file: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// RecordAMFI stores the NAVs of the instruments this system knows (by ISIN) and reports how many
// prices it recorded. q must be the system pool.
func RecordAMFI(ctx context.Context, q db.Q, data []byte) (int, error) {
	navs, err := ParseAMFI(bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	rows, err := q.Query(ctx, `SELECT id, isin FROM instrument WHERE isin LIKE 'INF%'`)
	if err != nil {
		return 0, err
	}
	known := map[string]int64{}
	for rows.Next() {
		var id int64
		var isin string
		if err := rows.Scan(&id, &isin); err != nil {
			rows.Close()
			return 0, err
		}
		known[isin] = id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, x := range navs {
		for _, isin := range x.ISINs {
			id, ok := known[isin]
			if !ok {
				continue
			}
			nav, _ := new(big.Rat).SetString(x.NAV)
			if err := RecordPrice(ctx, q, id, x.Date, "amfi", QtyText(nav.Mul(nav, big.NewRat(100, 1)))); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
