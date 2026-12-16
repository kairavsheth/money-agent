package sources

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

// Health states, worst last.
const (
	OK      = "ok"
	Quiet   = "quiet"   // working, but nothing new for a while (may be normal)
	Stale   = "stale"   // should have reported by now
	Off     = "off"     // switched off or never linked
	Failing = "failing" // an error the member can fix (sign in again, grant access)
)

// Thresholds. The phone sends a heartbeat every 6 hours; mailboxes and Splitwise are read every
// tick (15 minutes); a phone that reads SMS but got none in 3 days is unusual in India.
const (
	heartbeatStale = 12 * time.Hour
	syncStale      = 3 * time.Hour
	messagesQuiet  = 72 * time.Hour
)

// Feed is one way money news reaches the household, and how it is doing.
type Feed struct {
	Kind      string     `json:"kind"`  // phone | sms | notification | gmail | splitwise
	Label     string     `json:"label"` // phone label, mailbox address, "Splitwise"
	State     string     `json:"state"`
	Detail    string     `json:"detail"`              // one line for the member, e.g. "12 in the last 7 days"
	Error     string     `json:"error,omitempty"`     // the last error, as the system saw it
	LastSeen  *time.Time `json:"last_seen,omitempty"` // last heartbeat, sync or message
	Count7d   *int       `json:"count_7d,omitempty"`  // messages stored in the last 7 days
	Fix       string     `json:"fix,omitempty"`       // relink_gmail | link_gmail | relink_splitwise | link_splitwise | phone_permissions | open_app
	ID        *int64     `json:"id,omitempty"`        // device or mailbox id
	Shared    bool       `json:"shared,omitempty"`    // a household mailbox
	Backfill  string     `json:"backfill,omitempty"`  // gmail: "done" | "reading"
	Unread    *int       `json:"unread,omitempty"`    // sms/notification/gmail: messages no reader could parse yet
	AppVer    string     `json:"app_version,omitempty"`
	Permitted *bool      `json:"permitted,omitempty"` // phone: SMS and notification access both granted
}

// MemberHealth is one member's sources.
type MemberHealth struct {
	MemberID int64  `json:"member_id"`
	Name     string `json:"name"`
	State    string `json:"state"` // the worst of their sources
	Sources  []Feed `json:"sources"`
}

// Health is the household's sources-health view.
type Health struct {
	CheckedAt time.Time      `json:"checked_at"`
	State     string         `json:"state"`
	Members   []MemberHealth `json:"members"`
	Shared    []Feed         `json:"shared"`  // household mailboxes
	Backlog   int            `json:"backlog"` // stored messages the classifier pass has not read yet
}

var rank = map[string]int{OK: 0, Quiet: 1, Stale: 2, Off: 3, Failing: 4}

func worst(a, b string) string {
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// ForHousehold builds the view for every member of the household. q is the system (owner) role: the
// view shows mailbox addresses, phone labels and counts, never message text.
func ForHousehold(ctx context.Context, q db.Q, hh int64, now time.Time) (Health, error) {
	h := Health{CheckedAt: now, State: OK, Members: []MemberHealth{}, Shared: []Feed{}}
	idx := map[int64]int{}
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return h, err
	}
	ms, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (MemberHealth, error) {
		var m MemberHealth
		return m, r.Scan(&m.MemberID, &m.Name)
	})
	if err != nil {
		return h, err
	}
	for i := range ms {
		ms[i].State, ms[i].Sources = OK, []Feed{}
		idx[ms[i].MemberID] = i
	}
	add := func(member int64, s Feed) {
		if i, ok := idx[member]; ok {
			ms[i].Sources = append(ms[i].Sources, s)
			ms[i].State = worst(ms[i].State, s.State)
		}
	}

	// Phones, then what they read (SMS and notifications), per member.
	type phone struct {
		member                         int64
		hasPhone, smsOK, listenOK, any bool
	}
	phones := map[int64]*phone{}
	rows, err = q.Query(ctx, `SELECT id, member_id, label, last_heartbeat_at, last_sync_at, COALESCE(app_version, ''),
		sms_permission, listener_enabled FROM member_device WHERE household_id = $1 AND revoked_at IS NULL ORDER BY member_id, id`, hh)
	if err != nil {
		return h, err
	}
	type dev struct {
		id, member      int64
		label, ver      string
		beat, sync      *time.Time
		smsOK, listenOK *bool
	}
	devs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (dev, error) {
		var d dev
		return d, r.Scan(&d.id, &d.member, &d.label, &d.beat, &d.sync, &d.ver, &d.smsOK, &d.listenOK)
	})
	if err != nil {
		return h, err
	}
	for _, d := range devs {
		p := phones[d.member]
		if p == nil {
			p = &phone{member: d.member}
			phones[d.member] = p
		}
		p.hasPhone = true
		s := Feed{Kind: "phone", Label: d.label, State: OK, ID: &d.id, AppVer: d.ver, LastSeen: d.beat}
		if s.Label == "" {
			s.Label = "Phone"
		}
		if d.smsOK != nil && d.listenOK != nil {
			ok := *d.smsOK && *d.listenOK
			s.Permitted = &ok
			p.smsOK = p.smsOK || *d.smsOK
			p.listenOK = p.listenOK || *d.listenOK
		} else {
			p.any = true // no heartbeat with permissions yet: don't call SMS or notifications off
		}
		switch {
		case d.beat == nil:
			s.State, s.Detail, s.Fix = Stale, "Hasn't checked in yet: open the app on this phone", "open_app"
		case now.Sub(*d.beat) > heartbeatStale:
			s.State, s.Detail, s.Fix = Stale, "Last checked in "+ago(now, *d.beat)+": open the app, and keep battery saving off for it", "open_app"
		case s.Permitted != nil && !*s.Permitted:
			s.State, s.Fix = Failing, "phone_permissions"
			// Say when the phone said so: an older report may predate the permission being granted.
			s.Detail = missing(*d.smsOK, *d.listenOK) + " · reported " + ago(now, *d.beat)
		default:
			s.Detail = "Checked in " + ago(now, *d.beat)
		}
		if d.ver != "" {
			s.Detail += " · app " + d.ver
		}
		add(d.member, s)
	}

	type msgStat struct {
		last  *time.Time
		count int
	}
	stats := map[string]msgStat{}
	rows, err = q.Query(ctx, `SELECT member_id, source, max(received_at), count(*) FILTER (WHERE received_at > $2::timestamptz - interval '7 days')
		FROM raw_event WHERE household_id = $1 AND member_id IS NOT NULL AND source IN ('sms','notification')
		GROUP BY member_id, source`, hh, now)
	if err != nil {
		return h, err
	}
	var sm int64
	var ss string
	var st msgStat
	if _, err := pgx.ForEachRow(rows, []any{&sm, &ss, &st.last, &st.count}, func() error {
		stats[fmt.Sprintf("%d:%s", sm, ss)] = st
		return nil
	}); err != nil {
		return h, err
	}
	// Messages no reader has read yet, per member and source. Bank alert mails share the queue with
	// phone messages but are counted on their mailbox, not on the phone's SMS line. 'external' ones
	// wait for the backfill processor.
	unread, waiting := map[string]int{}, map[string]int{}
	rows, err = q.Query(ctx, `SELECT pa.member_id, r.source, pa.state = 'external', count(*)::int FROM parse_attempt pa
		JOIN raw_event r ON r.id = pa.raw_event_id
		WHERE pa.household_id = $1 AND pa.state IN ('pending','failed','external') AND r.source IN ('sms','notification')
		GROUP BY 1, 2, 3`, hh)
	if err != nil {
		return h, err
	}
	var (
		un   int
		usrc string
		uext bool
	)
	if _, err := pgx.ForEachRow(rows, []any{&sm, &usrc, &uext, &un}, func() error {
		if uext {
			waiting[fmt.Sprintf("%d:%s", sm, usrc)] = un
		} else {
			unread[fmt.Sprintf("%d:%s", sm, usrc)] = un
		}
		return nil
	}); err != nil {
		return h, err
	}
	for _, m := range ms {
		p := phones[m.MemberID]
		for _, kind := range []string{"sms", "notification"} {
			st := stats[fmt.Sprintf("%d:%s", m.MemberID, kind)]
			s := Feed{Kind: kind, Label: map[string]string{"sms": "SMS", "notification": "Notifications"}[kind], State: OK,
				LastSeen: st.last}
			c := st.count
			s.Count7d = &c
			permitted := p != nil && (p.any || (kind == "sms" && p.smsOK) || (kind == "notification" && p.listenOK))
			switch {
			case p == nil || !p.hasPhone:
				s.State, s.Detail = Off, "No phone linked"
			case !permitted:
				s.State, s.Fix = Failing, "phone_permissions"
				s.Detail = map[string]string{"sms": "SMS access is off on the phone", "notification": "Notification access is off on the phone"}[kind]
			case st.last == nil:
				s.State, s.Detail = Quiet, "Nothing read yet"
			case now.Sub(*st.last) > messagesQuiet:
				s.State, s.Detail = Quiet, "Nothing new since "+ago(now, *st.last)
			default:
				s.Detail = fmt.Sprintf("%d in the last 7 days", c)
			}
			key := fmt.Sprintf("%d:%s", m.MemberID, kind)
			if n := unread[key]; n > 0 {
				s.Unread = &n
				s.Detail += fmt.Sprintf(" · %d not read yet", n)
			}
			if n := waiting[key]; n > 0 {
				s.Detail += fmt.Sprintf(" · %d old ones waiting for the history reader", n)
			}
			add(m.MemberID, s)
		}
	}

	// Mailboxes: the job's last error, the last mail kept from each.
	rows, err = q.Query(ctx, `SELECT g.id, g.address, g.label, g.member_id, g.shared, g.status, COALESCE(g.status_reason, ''),
		g.last_synced_at, g.backfill_done, j.last_ok, COALESCE(j.last_error, ''),
		(SELECT max(m.created_at) FROM email_message m WHERE m.gmail_connection_id = g.id),
		(SELECT count(*) FROM email_message m WHERE m.gmail_connection_id = g.id AND m.created_at > $2::timestamptz - interval '7 days')::int,
		(SELECT count(*) FILTER (WHERE pa.state IN ('pending','failed')) FROM email_message m
			JOIN parse_attempt pa ON pa.raw_event_id = m.raw_event_id WHERE m.gmail_connection_id = g.id)::int,
		(SELECT count(*) FILTER (WHERE pa.state = 'external') FROM email_message m
			JOIN parse_attempt pa ON pa.raw_event_id = m.raw_event_id WHERE m.gmail_connection_id = g.id)::int
		FROM gmail_connection g LEFT JOIN job j ON j.kind = 'gmail_sync' AND j.household_id = g.household_id AND j.scope = 'gmail:' || g.id
		WHERE g.household_id = $1 AND g.status <> 'revoked' ORDER BY g.id`, hh, now)
	if err != nil {
		return h, err
	}
	type box struct {
		id                  int64
		addr, label, status string
		reason, jobErr      string
		member              *int64
		shared, backfill    bool
		synced, lastMail    *time.Time
		jobOK               *bool
		count               int
		alerts, alertsExt   int // bank alert mails not read yet / waiting for the history reader
	}
	boxes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (box, error) {
		var b box
		return b, r.Scan(&b.id, &b.addr, &b.label, &b.member, &b.shared, &b.status, &b.reason, &b.synced, &b.backfill,
			&b.jobOK, &b.jobErr, &b.lastMail, &b.count, &b.alerts, &b.alertsExt)
	})
	if err != nil {
		return h, err
	}
	hasMail := map[int64]bool{}
	for _, b := range boxes {
		s := Feed{Kind: "gmail", Label: b.addr, State: OK, ID: &b.id, Shared: b.shared, LastSeen: b.synced}
		c := b.count
		s.Count7d = &c
		s.Backfill = "reading"
		if b.backfill {
			s.Backfill = "done"
		}
		switch {
		case b.status == "expired":
			s.State, s.Fix, s.Detail, s.Error = Failing, "relink_gmail", "Google sign-in expired: link this mailbox again", b.reason
		case b.jobOK != nil && !*b.jobOK:
			s.State, s.Detail, s.Error = Failing, "Reading failed on the last try", b.jobErr
		case b.synced == nil:
			s.State, s.Detail = Stale, "Not read yet"
		case now.Sub(*b.synced) > syncStale:
			s.State, s.Detail = Stale, "Last read "+ago(now, *b.synced)
		default:
			s.Detail = fmt.Sprintf("Read %s · %d kept in the last 7 days", ago(now, *b.synced), c)
		}
		if b.alerts > 0 {
			n := b.alerts
			s.Unread = &n
			s.Detail += fmt.Sprintf(" · %d bank alerts not read yet", n)
		}
		if b.alertsExt > 0 {
			s.Detail += fmt.Sprintf(" · %d old alerts waiting for the history reader", b.alertsExt)
		}
		if b.label != "" {
			s.Detail = b.label + " · " + s.Detail
		}
		if b.shared || b.member == nil {
			h.Shared = append(h.Shared, s)
			h.State = worst(h.State, s.State)
			continue
		}
		hasMail[*b.member] = true
		add(*b.member, s)
	}
	for _, m := range ms {
		if !hasMail[m.MemberID] {
			add(m.MemberID, Feed{Kind: "gmail", Label: "Email", State: Off, Detail: "No mailbox linked", Fix: "link_gmail"})
		}
	}

	// Splitwise, one per member.
	rows, err = q.Query(ctx, `SELECT c.member_id, c.status, COALESCE(c.status_reason, ''), c.last_synced_at, j.last_ok, COALESCE(j.last_error, ''),
		(SELECT count(*) FROM splitwise_link l WHERE l.member_id = c.member_id AND l.remote_updated_at > $2::timestamptz - interval '7 days')::int
		FROM splitwise_connection c LEFT JOIN job j ON j.kind = 'splitwise_poll' AND j.household_id = c.household_id AND j.scope = 'member:' || c.member_id
		WHERE c.household_id = $1`, hh, now)
	if err != nil {
		return h, err
	}
	hasSW := map[int64]bool{}
	var (
		swMember        int64
		swStatus, swWhy string
		swErr           string
		swSync          *time.Time
		swOK            *bool
		swCount         int
	)
	if _, err := pgx.ForEachRow(rows, []any{&swMember, &swStatus, &swWhy, &swSync, &swOK, &swErr, &swCount}, func() error {
		hasSW[swMember] = true
		s := Feed{Kind: "splitwise", Label: "Splitwise", State: OK, LastSeen: swSync}
		c := swCount
		s.Count7d = &c
		switch {
		case swStatus == "expired" || swStatus == "revoked":
			s.State, s.Fix, s.Detail, s.Error = Failing, "relink_splitwise", "Splitwise access ended: link it again", swWhy
		case swStatus == "pending":
			s.State, s.Fix, s.Detail = Off, "link_splitwise", "Linking wasn't finished"
		case swOK != nil && !*swOK:
			s.State, s.Detail, s.Error = Failing, "Reading failed on the last try", swErr
		case swSync == nil:
			s.State, s.Detail = Stale, "Not read yet"
		case now.Sub(*swSync) > syncStale:
			s.State, s.Detail = Stale, "Last read "+ago(now, *swSync)
		default:
			s.Detail = fmt.Sprintf("Read %s · %d changed in the last 7 days", ago(now, *swSync), c)
		}
		add(swMember, s)
		return nil
	}); err != nil {
		return h, err
	}
	for _, m := range ms {
		if !hasSW[m.MemberID] {
			add(m.MemberID, Feed{Kind: "splitwise", Label: "Splitwise", State: Off, Detail: "Not linked", Fix: "link_splitwise"})
		}
	}

	// Messages stored but not yet read by the classifier pass.
	if err := q.QueryRow(ctx, `SELECT count(*) FROM raw_event r WHERE r.household_id = $1
		AND r.source IN ('sms','notification','email','gmail')
		AND r.id > COALESCE((SELECT last_raw_event_id FROM raw_event_scan WHERE household_id = $1), 0)`, hh).Scan(&h.Backlog); err != nil {
		return h, err
	}
	for i := range ms {
		// "Off" for a source a member never set up is a choice, not a problem for the household.
		h.State = worst(h.State, softOff(ms[i].State))
	}
	h.Members = ms
	return h, nil
}

func softOff(s string) string {
	if s == Off {
		return Quiet
	}
	return s
}

func missing(sms, listen bool) string {
	switch {
	case !sms && !listen:
		return "SMS and notification access are off"
	case !sms:
		return "SMS access is off"
	}
	return "Notification access is off"
}

func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < 2*time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}
