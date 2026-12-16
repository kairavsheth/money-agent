package books

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/money"
)

// BeanError is one problem bean-check reported.
type BeanError struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Account string `json:"account,omitempty"`
	Date    string `json:"date,omitempty"`
}

type beanOutput struct {
	Errors   []BeanError       `json:"errors"`
	Balances map[string]string `json:"balances"`
}

// Diff is an account whose balance differs between Postgres and Beancount.
type Diff struct {
	Account   string `json:"account"`
	Postgres  int64  `json:"postgres_paise"`
	Beancount int64  `json:"beancount_paise"`
}

type Report struct {
	Scope      string      `json:"scope"`
	FileSHA256 string      `json:"file_sha256"`
	Accounts   int         `json:"accounts"`
	BeanErrors []BeanError `json:"bean_errors"`
	Diffs      []Diff      `json:"diffs"`
}

func (r Report) OK() bool { return len(r.BeanErrors) == 0 && len(r.Diffs) == 0 }

// Checker runs bean-check. Command is the argv prefix; the file path is appended,
// e.g. ["python3", "/app/beancheck.py"].
type Checker struct {
	Command []string
}

// Run writes the file to a temp dir, runs bean-check and compares every account balance.
func (c Checker) Run(ctx context.Context, scope string, file []byte, pgBal map[string]int64) (Report, error) {
	sum := sha256.Sum256(file)
	rep := Report{Scope: scope, FileSHA256: hex.EncodeToString(sum[:]), BeanErrors: []BeanError{}, Diffs: []Diff{}}
	dir, err := os.MkdirTemp("", "books")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "books.beancount")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		return rep, err
	}
	if len(c.Command) == 0 {
		return rep, fmt.Errorf("no bean-check command configured")
	}
	cmd := exec.CommandContext(ctx, c.Command[0], append(c.Command[1:], path)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return rep, fmt.Errorf("bean-check: %w: %s", err, stderr.String())
	}
	var bo beanOutput
	if err := json.Unmarshal(out, &bo); err != nil {
		return rep, fmt.Errorf("bean-check output: %w", err)
	}
	rep.BeanErrors = append(rep.BeanErrors, bo.Errors...)
	names := map[string]bool{}
	for a := range pgBal {
		names[a] = true
	}
	for a := range bo.Balances {
		names[a] = true
	}
	list := make([]string, 0, len(names))
	for a := range names {
		list = append(list, a)
	}
	sort.Strings(list)
	rep.Accounts = len(list)
	for _, a := range list {
		var bc int64
		if s, ok := bo.Balances[a]; ok {
			if bc, err = money.ParsePaise(s); err != nil {
				return rep, fmt.Errorf("bean balance %s=%q: %w", a, s, err)
			}
		}
		if bc != pgBal[a] {
			rep.Diffs = append(rep.Diffs, Diff{a, pgBal[a], bc})
		}
	}
	return rep, nil
}

// Store keeps each night's file. Keys are versioned by date.
type Store interface {
	Put(ctx context.Context, key string, data []byte) error
}

// Nightly exports and checks the household book, and each member's own view when memberQ is given.
// Any problem opens a "books don't add up" item for the admin naming the accounts and dates. A failed
// statement assertion is reported by the ledger's own assertion check ("missing transaction"), so here
// it only counts as a problem if Postgres and Beancount disagree about it.
func Nightly(ctx context.Context, sys db.Q, householdID int64, chk Checker, store Store, now time.Time,
	memberViews func(func(scope string, q db.Q) error) error) ([]Report, error) {
	var title string
	if err := sys.QueryRow(ctx, `SELECT name FROM household WHERE id = $1`, householdID).Scan(&title); err != nil {
		return nil, err
	}
	pgFailed, err := failedAssertions(ctx, sys, householdID)
	if err != nil {
		return nil, err
	}
	var reports []Report
	check := func(scope string, q db.Q) error {
		file, bal, err := Export(ctx, q, householdID, title)
		if err != nil {
			return err
		}
		rep, err := chk.Run(ctx, scope, file, bal)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("books/%d/%s/%s.beancount", householdID, now.Format("2006-01-02"), strings.ReplaceAll(scope, ":", "-"))
		if store != nil {
			if err := store.Put(ctx, key, file); err != nil {
				return err
			}
		}
		// Balance failures Postgres also sees are missing transactions, not bugs.
		var unexplained []BeanError
		for _, e := range rep.BeanErrors {
			if e.Kind == "BalanceError" && pgFailed[e.Account+"@"+e.Date] {
				continue
			}
			unexplained = append(unexplained, e)
		}
		report, _ := json.Marshal(rep)
		if _, err := sys.Exec(ctx, `INSERT INTO books_check_run (household_id, scope, file_sha256, object_key, bean_errors, mismatches, report)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, householdID, scope, rep.FileSHA256, key, len(rep.BeanErrors), len(rep.Diffs), report); err != nil {
			return err
		}
		// Last night's card for this scope gives way to tonight's (or to clean books).
		if _, err := sys.Exec(ctx, `UPDATE inbox_item SET status = 'resolved', resolved_at = now()
			WHERE household_id = $1 AND kind = 'books_mismatch' AND status = 'open'
			  AND payload->>'scope' = $2 AND dedupe_key <> $3`, householdID, scope, "books:"+scope+":"+rep.FileSHA256); err != nil {
			return err
		}
		if len(unexplained) > 0 || len(rep.Diffs) > 0 {
			var parts []string
			for _, d := range rep.Diffs {
				parts = append(parts, fmt.Sprintf("%s (Postgres %s, Beancount %s)", d.Account, money.Format(d.Postgres), money.Format(d.Beancount)))
			}
			for _, e := range unexplained {
				s := e.Kind
				if e.Account != "" {
					s += " " + e.Account + " on " + e.Date
				}
				parts = append(parts, s)
			}
			if _, err := inbox.Open(ctx, sys, inbox.Item{HouseholdID: householdID, Kind: "books_mismatch",
				DedupeKey: "books:" + scope + ":" + rep.FileSHA256,
				Title:     fmt.Sprintf("Books don't add up (%s): %s", scope, strings.Join(parts, "; ")),
				Payload:   map[string]any{"scope": scope, "object_key": key, "diffs": rep.Diffs, "bean_errors": unexplained}}); err != nil {
				return err
			}
		}
		reports = append(reports, rep)
		return nil
	}
	if err := check("household", sys); err != nil {
		return reports, err
	}
	if memberViews != nil {
		if err := memberViews(check); err != nil {
			return reports, err
		}
	}
	return reports, nil
}

// failedAssertions lists assertions Postgres sees failing, keyed the way bean-check reports them.
func failedAssertions(ctx context.Context, q db.Q, householdID int64) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT a.name, b.as_of + 1 FROM balance_assertion b JOIN account a ON a.id = b.account_id
		WHERE b.household_id = $1 AND NOT EXISTS (SELECT 1 FROM balance_assertion o WHERE o.account_id = b.account_id AND o.as_of = b.as_of
		  AND o.balance_paise <> b.balance_paise)
		  AND b.balance_paise <> COALESCE((SELECT SUM(p.amount_paise) FROM posting p
		  JOIN journal_entry e ON e.id = p.entry_id WHERE p.account_id = b.account_id AND e.entry_date <= b.as_of), 0)`, householdID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var a string
		var d time.Time
		if err := rows.Scan(&a, &d); err != nil {
			return nil, err
		}
		out[a+"@"+d.Format("2006-01-02")] = true
	}
	return out, rows.Err()
}
