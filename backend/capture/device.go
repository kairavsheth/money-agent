package capture

import (
	"context"
	"fmt"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/inbox"
)

// Heartbeat is what the phone reports every 6 hours.
type Heartbeat struct {
	AppVersion      string `json:"app_version"`
	SMSPermission   bool   `json:"sms_permission"`
	ListenerEnabled bool   `json:"listener_enabled"`
}

// RecordHeartbeat stamps the device and opens an item when capture is switched off on the phone.
func RecordHeartbeat(ctx context.Context, q db.Q, c Caller, hb Heartbeat, now time.Time) error {
	if _, err := q.Exec(ctx, `UPDATE member_device SET last_heartbeat_at = $2, app_version = NULLIF($3, ''),
		sms_permission = $4, listener_enabled = $5 WHERE id = $1`, c.DeviceID, now, hb.AppVersion, hb.SMSPermission, hb.ListenerEnabled); err != nil {
		return err
	}
	if hb.SMSPermission && hb.ListenerEnabled {
		return nil
	}
	_, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &c.MemberID, Kind: "sync_error",
		DedupeKey: fmt.Sprintf("capture-off:%d:%s", c.DeviceID, now.In(IST).Format("2006-01-02")),
		Title:     "Capture is switched off on this phone: grant SMS access and notification access",
		Payload:   hb})
	return err
}

// heartbeatStale: the phone sends one every 6 hours, so two missed in a row means the listener died.
const heartbeatStale = 12 * time.Hour

// CheckHeartbeats opens an item for each phone that has gone quiet (once per phone per day).
func CheckHeartbeats(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT id, member_id, label, last_heartbeat_at FROM member_device
		WHERE household_id = $1 AND revoked_at IS NULL AND last_heartbeat_at IS NOT NULL AND last_heartbeat_at < $2`,
		hh, now.Add(-heartbeatStale))
	if err != nil {
		return 0, err
	}
	type dev struct {
		id, member int64
		label      string
		last       time.Time
	}
	var devs []dev
	for rows.Next() {
		var d dev
		if err := rows.Scan(&d.id, &d.member, &d.label, &d.last); err != nil {
			rows.Close()
			return 0, err
		}
		devs = append(devs, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, d := range devs {
		m := d.member
		isNew, err := inbox.Open(ctx, q, inbox.Item{HouseholdID: hh, MemberID: &m, Kind: "sync_error",
			DedupeKey: fmt.Sprintf("heartbeat:%d:%s", d.id, now.In(IST).Format("2006-01-02")),
			Title:     fmt.Sprintf("%s hasn't checked in since %s: open the app so capture keeps running", label(d.label), d.last.In(IST).Format("2 Jan 15:04")),
			Payload:   map[string]any{"device_id": d.id, "last_heartbeat_at": d.last}})
		if err != nil {
			return n, err
		}
		if isNew {
			n++
		}
	}
	return n, nil
}

func label(l string) string {
	if l == "" {
		return "Your phone"
	}
	return l
}

// SetFCMToken stores the phone's push token.
func SetFCMToken(ctx context.Context, q db.Q, c Caller, token string) error {
	_, err := q.Exec(ctx, `UPDATE member_device SET fcm_token = NULLIF($2, '') WHERE id = $1`, c.DeviceID, token)
	return err
}
