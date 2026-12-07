// Package places turns the phone's coarse location fixes into household places and uses them to
// say where a payment happened.
//
// A fix (lat, lon, accuracy, and the area and city the phone's own geocoder named) is clustered
// into a place: the nearest place of the household whose centre is within its radius, else a new
// one centred on the fix rounded to 4 decimals (about 11 m). A fix too coarse to cluster (accuracy
// worse than CoarseM) only names a city. Raw fixes are kept KeepDays and then purged; places keep
// only the rounded centre, area and city.
//
// A captured alert carries the fix the phone had when it arrived (place_from 'capture'). Any other
// payment (an emailed alert, a parsed-later SMS) gets the paying member's fix within Window of the
// payment time (place_from 'nearby'), so trips and merchants can be told apart by city.
package places

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

const (
	// RadiusM is a new place's radius: a mall, a market street, a campus block.
	RadiusM = 150
	// CoarseM: a fix less accurate than this names only its city.
	CoarseM = 1000
	// Window: a fix this close in time to a payment says where the payer was.
	Window = 20 * time.Minute
	// KeepDays: raw fixes are dropped after this many days (spec, Location).
	KeepDays = 30
	// MaxBatch fixes per upload.
	MaxBatch = 500
)

// Fix is one location reading from a phone.
type Fix struct {
	Lat       float64   `json:"lat"`
	Lon       float64   `json:"lon"`
	AccuracyM int       `json:"accuracy_m,omitempty"`
	At        time.Time `json:"at"`
	Area      string    `json:"area,omitempty"`    // neighbourhood, from the phone's geocoder
	City      string    `json:"city,omitempty"`    // locality
	Country   string    `json:"country,omitempty"` // ISO code
}

// Validate checks a fix's shape.
func (f Fix) Validate() error {
	switch {
	case f.At.IsZero():
		return errors.New("at is required")
	case math.IsNaN(f.Lat) || math.IsNaN(f.Lon) || f.Lat < -90 || f.Lat > 90 || f.Lon < -180 || f.Lon > 180:
		return errors.New("lat/lon out of range")
	case f.Lat == 0 && f.Lon == 0:
		return errors.New("no position")
	case f.AccuracyM < 0:
		return errors.New("accuracy_m must not be negative")
	case len(f.Area) > 100 || len(f.City) > 100 || len(f.Country) > 10:
		return errors.New("area, city or country too long")
	}
	return nil
}

func clean(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// Resolve finds or creates the household place a fix falls in; 0 when the fix names nothing
// usable (too coarse and no city). q must be the owner role.
func Resolve(ctx context.Context, q db.Q, hh int64, f Fix) (int64, error) {
	if err := f.Validate(); err != nil {
		return 0, err
	}
	area, city, country := clean(f.Area), clean(f.City), clean(f.Country)
	if f.AccuracyM > CoarseM {
		if city == nil {
			return 0, nil
		}
		var id int64
		err := q.QueryRow(ctx, `SELECT id FROM place WHERE household_id = $1 AND center_lat IS NULL AND lower(city) = lower($2)
			ORDER BY id LIMIT 1`, hh, *city).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			err = q.QueryRow(ctx, `INSERT INTO place (household_id, city, country) VALUES ($1, $2, $3) RETURNING id`,
				hh, *city, country).Scan(&id)
		}
		return id, err
	}
	var id int64
	// Equirectangular distance in metres: exact enough inside a few kilometres.
	err := q.QueryRow(ctx, `SELECT id FROM (
			SELECT id, radius_m, 111320 * sqrt(power($2::float8 - center_lat::float8, 2)
				+ power(cos(radians($2::float8)) * ($3::float8 - center_lon::float8), 2)) AS d
			FROM place WHERE household_id = $1 AND center_lat IS NOT NULL
			  AND center_lat BETWEEN $2::float8 - 0.02 AND $2::float8 + 0.02) c
		WHERE d <= greatest(coalesce(radius_m, $4), $4) ORDER BY d, id LIMIT 1`, hh, f.Lat, f.Lon, RadiusM).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, `INSERT INTO place (household_id, label, city, country, area, center_lat, center_lon, radius_m)
			VALUES ($1, $2, $3, $4, $2, round($5::numeric, 4), round($6::numeric, 4), $7) RETURNING id`,
			hh, area, city, country, f.Lat, f.Lon, RadiusM).Scan(&id)
		return id, err
	}
	if err != nil {
		return 0, err
	}
	// A place first seen without a geocoder answer takes the names a later fix brings.
	_, err = q.Exec(ctx, `UPDATE place SET city = COALESCE(city, $2), area = COALESCE(area, $3), label = COALESCE(label, $3),
		country = COALESCE(country, $4) WHERE id = $1 AND (city IS NULL OR area IS NULL)`, id, city, area, country)
	return id, err
}

// Record stores a phone's fixes (a fix already sent is skipped) and clusters each. It returns how
// many were new. q must be the owner role.
func Record(ctx context.Context, q db.Q, hh, member, device int64, fixes []Fix) (int, error) {
	if len(fixes) > MaxBatch {
		return 0, fmt.Errorf("at most %d fixes per batch", MaxBatch)
	}
	n := 0
	for i, f := range fixes {
		if err := f.Validate(); err != nil {
			return n, fmt.Errorf("fix %d: %w", i, err)
		}
		pid, err := Resolve(ctx, q, hh, f)
		if err != nil {
			return n, err
		}
		var acc *int
		if f.AccuracyM > 0 {
			acc = &f.AccuracyM
		}
		var place *int64
		if pid != 0 {
			place = &pid
		}
		tag, err := q.Exec(ctx, `INSERT INTO location_sample (household_id, member_id, device_id, at, lat, lon, accuracy_m, place_id)
			VALUES ($1, $2, $3, $4, round($5::numeric, 5), round($6::numeric, 5), $7, $8) ON CONFLICT DO NOTHING`,
			hh, member, device, f.At, f.Lat, f.Lon, acc, place)
		if err != nil {
			return n, err
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

// Enrich gives a place to the household's recent proposals that have none, from the paying
// member's fix nearest the payment time within Window. It returns how many it placed.
func Enrich(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	tag, err := q.Exec(ctx, `UPDATE txn_proposal tp SET place_id = s.pid, place_from = 'nearby'
		FROM (SELECT p.id, (SELECT ls.place_id FROM location_sample ls
				WHERE ls.household_id = p.household_id AND ls.place_id IS NOT NULL
				  AND ls.member_id = COALESCE(p.spent_by_member_id, p.member_id)
				  AND ls.at BETWEEN p.occurred_at - $3::interval AND p.occurred_at + $3::interval
				ORDER BY abs(extract(epoch FROM ls.at - p.occurred_at)), ls.id LIMIT 1) AS pid
			FROM txn_proposal p
			WHERE p.household_id = $1 AND p.place_id IS NULL AND p.occurred_at IS NOT NULL
			  AND p.occurred_at > $2::timestamptz - make_interval(days => $4)) s
		WHERE tp.id = s.id AND s.pid IS NOT NULL`,
		hh, now, fmt.Sprintf("%d seconds", int(Window.Seconds())), KeepDays)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// Purge drops raw fixes older than KeepDays (the places they made stay).
func Purge(ctx context.Context, q db.Q, hh int64, now time.Time) (int, error) {
	tag, err := q.Exec(ctx, `DELETE FROM location_sample WHERE household_id = $1 AND at < $2`, hh, now.AddDate(0, 0, -KeepDays))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// Label is how a place reads: "Koregaon Park, Pune", or the one name there is.
func Label(label, area, city *string) string {
	var parts []string
	first := label
	if first == nil || *first == "" {
		first = area
	}
	if first != nil && *first != "" {
		parts = append(parts, *first)
	}
	if city != nil && *city != "" && (len(parts) == 0 || !strings.EqualFold(parts[0], *city)) {
		parts = append(parts, *city)
	}
	return strings.Join(parts, ", ")
}
