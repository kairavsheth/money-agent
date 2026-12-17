package gmail

import (
	"bytes"
	"context"
	"fmt"
	"net/mail"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Reattribute moves a mailbox's stored mail to whoever its aliases now say it is for (Kairav
// 2026-12-15: an alias added late left a member's statements with someone else). Each message's
// To / Cc / Delivered-To headers are read again from the stored raw mail. A moved message's
// attachments that weren't imported go back to pending, so they are read again for their member
// (with that member's details for passwords), and their old cards close. Mail that now goes to an
// alias the household doesn't read is set aside the same way: attachments ignored, cards closed.
// Imported statements, booked payments and the raw event (append-only) stay as they are. It clears the mailbox's flag.
func (s *Syncer) Reattribute(ctx context.Context, connID int64) (moved, dropped int, err error) {
	c, err := s.load(ctx, connID)
	if err != nil {
		return 0, 0, err
	}
	aliases, err := s.aliases(ctx, c.id)
	if err != nil {
		return 0, 0, err
	}
	type msg struct {
		raw, member int64
		shared      bool
		key         string
	}
	rows, err := s.Sys.Query(ctx, `SELECT raw_event_id, member_id, household_shared, object_key FROM email_message
		WHERE gmail_connection_id = $1 ORDER BY raw_event_id`, c.id)
	if err != nil {
		return 0, 0, err
	}
	msgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (msg, error) {
		var m msg
		return m, r.Scan(&m.raw, &m.member, &m.shared, &m.key)
	})
	if err != nil {
		return 0, 0, err
	}
	for _, m := range msgs {
		data, _, err := s.Intake.Store.Get(ctx, m.key)
		if err != nil {
			return moved, dropped, fmt.Errorf("message %d: %w", m.raw, err)
		}
		member, shared := Recipient(aliases, recipients(data), c.member, c.shared, c.linkedBy)
		switch {
		case member == 0:
			n, err := s.setAside(ctx, c.household, m.raw)
			if err != nil {
				return moved, dropped, err
			}
			if n > 0 {
				dropped++
			}
		case member != m.member || shared != m.shared:
			if err := s.move(ctx, c.household, m.raw, member, shared); err != nil {
				return moved, dropped, err
			}
			moved++
		}
	}
	_, err = s.Sys.Exec(ctx, `UPDATE gmail_connection SET reattribute = false WHERE id = $1`, c.id)
	return moved, dropped, err
}

// recipients reads the addresses a stored message was sent to, as the sync's metadata read does.
func recipients(raw []byte) []string {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	var out []string
	for _, h := range []string{"To", "Cc", "Delivered-To", "X-Original-To"} {
		out = append(out, m.Header[h]...)
	}
	return out
}

// closeCards resolves the open cards about a message's attachments.
const closeCards = `UPDATE inbox_item i SET status = 'resolved', resolved_at = now()
	FROM email_attachment a WHERE a.raw_event_id = $1 AND i.household_id = $2 AND i.status = 'open'
	AND i.dedupe_key LIKE 'email_att:' || a.id || ':%'`

func (s *Syncer) move(ctx context.Context, household, raw, member int64, shared bool) error {
	return db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, closeCards, raw, household); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE email_message SET member_id = $2, household_shared = $3 WHERE raw_event_id = $1`,
			raw, member, shared); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE email_attachment SET member_id = $2,
				status = CASE WHEN status IN ('locked', 'unmatched', 'unreadable') THEN 'pending' ELSE status END
			WHERE raw_event_id = $1`, raw, member); err != nil {
			return err
		}
		return nil
	})
}

// setAside ignores a message's attachments that weren't imported and closes their cards. It
// returns how many attachments it set aside.
func (s *Syncer) setAside(ctx context.Context, household, raw int64) (int64, error) {
	var n int64
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, closeCards, raw, household); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE email_attachment SET status = 'ignored', detail = detail || '{"reason": "sent to an alias that isn''t read"}'
			WHERE raw_event_id = $1 AND status IN ('pending', 'locked', 'unmatched', 'unreadable')`, raw)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

// fillSentTo reads the address that mail stored before email_message.sent_to existed was sent to,
// from the stored raw mail, 50 a sync (each is an R2 read inside the sync's time) (migration 505; statement cards show it).
func (s *Syncer) fillSentTo(ctx context.Context, c conn) error {
	rows, err := s.Sys.Query(ctx, `SELECT raw_event_id, object_key FROM email_message
		WHERE gmail_connection_id = $1 AND sent_to IS NULL ORDER BY raw_event_id DESC LIMIT 50`, c.id)
	if err != nil {
		return err
	}
	type msg struct {
		raw int64
		key string
	}
	msgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (msg, error) {
		var m msg
		return m, r.Scan(&m.raw, &m.key)
	})
	if err != nil || len(msgs) == 0 {
		return err
	}
	aliases, err := s.aliases(ctx, c.id)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		to := strings.ToLower(c.address)
		if data, _, err := s.Intake.Store.Get(ctx, m.key); err == nil {
			to = SentTo(aliases, recipients(data), c.address)
		}
		if _, err := s.Sys.Exec(ctx, `UPDATE email_message SET sent_to = $2 WHERE raw_event_id = $1`, m.raw, to); err != nil {
			return err
		}
	}
	return nil
}
