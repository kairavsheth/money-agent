// Package comments keeps the household's comments on transactions: anyone who can see a
// transaction can add one and read them all, newest last.
//
// A comment is written against the transaction's posted entry or, while it is only a proposal (a
// card not yet filed), against the proposal. Reads gather the whole transaction: every entry from
// the same raw event (History folds them into one row) and every proposal posted to them, so a
// comment made on a card stays with the payment once it is filed.
//
// It runs on the owner role, filtered to one household; the API first checks, as the member, that
// the entry or proposal is theirs to see (row-level security).
package comments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid comment")
	ErrNotYours = errors.New("only its author can delete a comment")
)

// MaxLen is the longest comment, in characters.
const MaxLen = 1000

// Comment is one comment as the phone shows it. The proposal's own note (said or typed when it
// was filed) comes first as a comment with ID 0 and Note set.
type Comment struct {
	ID       int64  `json:"id"`
	MemberID int64  `json:"member_id"`
	Author   string `json:"author"`
	Body     string `json:"body"`
	At       string `json:"at"`
	Mine     bool   `json:"mine"`
	Note     bool   `json:"note,omitempty"`
}

// Target is the transaction a comment is about.
type Target struct {
	entries   []int64 // the entry group, empty while it is only a proposal
	proposals []int64
}

// ForEntry resolves a posted entry (any entry of its group) to its transaction.
func ForEntry(ctx context.Context, q db.Q, hh, entryID int64) (Target, error) {
	var t Target
	rows, err := q.Query(ctx, `SELECT e.id FROM journal_entry e
		WHERE e.household_id = $1 AND (e.id = $2 OR (e.raw_event_id IS NOT NULL AND
			e.raw_event_id = (SELECT raw_event_id FROM journal_entry WHERE id = $2 AND household_id = $1)))
		ORDER BY e.id`, hh, entryID)
	if err != nil {
		return t, err
	}
	if t.entries, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		return t, err
	}
	if len(t.entries) == 0 {
		return t, ErrNotFound
	}
	rows, err = q.Query(ctx, `SELECT id FROM txn_proposal WHERE household_id = $1 AND entry_id = ANY($2) ORDER BY id`, hh, t.entries)
	if err != nil {
		return t, err
	}
	t.proposals, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	return t, err
}

// ForProposal resolves a proposal to its transaction (its entry group once posted).
func ForProposal(ctx context.Context, q db.Q, hh, proposalID int64) (Target, error) {
	var entry *int64
	err := q.QueryRow(ctx, `SELECT entry_id FROM txn_proposal WHERE id = $1 AND household_id = $2`, proposalID, hh).Scan(&entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return Target{}, ErrNotFound
	}
	if err != nil {
		return Target{}, err
	}
	if entry != nil {
		t, err := ForEntry(ctx, q, hh, *entry)
		if err != nil {
			return t, err
		}
		if !contains(t.proposals, proposalID) {
			t.proposals = append(t.proposals, proposalID)
		}
		return t, nil
	}
	return Target{proposals: []int64{proposalID}}, nil
}

func contains(xs []int64, x int64) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// List returns the transaction's comments, oldest first, the proposal's note first of all.
func List(ctx context.Context, q db.Q, hh, me int64, t Target) ([]Comment, error) {
	out := []Comment{}
	if len(t.proposals) > 0 {
		rows, err := q.Query(ctx, `SELECT p.member_id, m.display_name, p.note, COALESCE(p.decided_at, p.created_at)
			FROM txn_proposal p JOIN member m ON m.id = p.member_id
			WHERE p.household_id = $1 AND p.id = ANY($2) AND COALESCE(btrim(p.note), '') <> '' ORDER BY p.id`, hh, t.proposals)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var c Comment
			var at time.Time
			if err := rows.Scan(&c.MemberID, &c.Author, &c.Body, &at); err != nil {
				rows.Close()
				return nil, err
			}
			c.At, c.Mine, c.Note = at.UTC().Format(time.RFC3339), c.MemberID == me, true
			out = append(out, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	rows, err := q.Query(ctx, `SELECT k.id, k.member_id, m.display_name, k.body, k.created_at
		FROM txn_comment k JOIN member m ON m.id = k.member_id
		WHERE k.household_id = $1 AND k.deleted_at IS NULL AND (k.entry_id = ANY($2) OR k.proposal_id = ANY($3))
		ORDER BY k.created_at, k.id`, hh, t.entries, t.proposals)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Comment
		var at time.Time
		if err := rows.Scan(&c.ID, &c.MemberID, &c.Author, &c.Body, &at); err != nil {
			return nil, err
		}
		c.At, c.Mine = at.UTC().Format(time.RFC3339), c.MemberID == me
		out = append(out, c)
	}
	return out, rows.Err()
}

// Clean trims a comment and checks its length.
func Clean(body string) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", fmt.Errorf("%w: write something", ErrInvalid)
	}
	if utf8.RuneCountInString(body) > MaxLen {
		return "", fmt.Errorf("%w: a comment is at most %d characters", ErrInvalid, MaxLen)
	}
	return body, nil
}

// Add writes a comment by member on the transaction: on its first entry once posted, else on its
// proposal.
func Add(ctx context.Context, q db.Q, hh, member int64, t Target, body string, now time.Time) (Comment, error) {
	body, err := Clean(body)
	if err != nil {
		return Comment{}, err
	}
	var entry, prop *int64
	switch {
	case len(t.entries) > 0:
		entry = &t.entries[0]
	case len(t.proposals) > 0:
		prop = &t.proposals[0]
	default:
		return Comment{}, ErrNotFound
	}
	c := Comment{MemberID: member, Body: body, Mine: true, At: now.UTC().Format(time.RFC3339)}
	err = q.QueryRow(ctx, `INSERT INTO txn_comment (household_id, entry_id, proposal_id, member_id, body, created_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id, (SELECT display_name FROM member WHERE id = $4)`,
		hh, entry, prop, member, body, now).Scan(&c.ID, &c.Author)
	return c, err
}

// Delete hides a comment; only its author may.
func Delete(ctx context.Context, q db.Q, hh, member, id int64, now time.Time) error {
	var author int64
	err := q.QueryRow(ctx, `SELECT member_id FROM txn_comment WHERE id = $1 AND household_id = $2 AND deleted_at IS NULL`, id, hh).Scan(&author)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if author != member {
		return ErrNotYours
	}
	_, err = q.Exec(ctx, `UPDATE txn_comment SET deleted_at = $2 WHERE id = $1`, id, now)
	return err
}
