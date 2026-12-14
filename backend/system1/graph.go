// Package system1 is System 1 (Kairav, 2026-12-11, "System 1 model driving the app UI"): a decision
// model that runs ahead of time on new events and stores what it thinks, so Home reads it without
// waiting.
//
//   - The related-history graph is one Postgres edge table, assoc (migration 210), kept up to date by
//     a trigger in the same transaction as each filing. Edges are decayed counts with the chips'
//     60-day half-life. Embeddings are used only to find similar payees for a payee never filed.
//   - For each new payment, a state is built from the graph and System One questions are asked
//     (router task s1_decide: Clef 2, then Clef): which whole answer, which category, and whether it is
//     like the member's other open payments at the same payee. The result is logged in s1_decision.
//   - For each member, Home's cards below the pinned safety band are scored and the scores stored
//     in s1_order.
//
// The grounding rule holds throughout: the model only returns probabilities over the ids it was
// given, unknown ids are dropped, and Go fills every number and label. When no model answers, the
// rules decide (home's counting chips, cards' rule ranker).
package system1

import (
	"context"
	"math"
	"time"

	"github.com/kairavsheth/money-agent/backend/db"
)

// HalfLifeDays is how fast an edge's weight halves.
const HalfLifeDays = 60.0

// Edge is one assoc row with its weight decayed to now.
type Edge struct {
	SrcType, SrcID, Rel, DstType, DstID string
	N                                   int
	W                                   float64
}

// Node names one end of an edge.
type Node struct{ Type, ID string }

// Edges reads every edge out of the given nodes, heaviest first, with weights decayed to now.
func Edges(ctx context.Context, q db.Q, hh int64, from []Node, now time.Time) ([]Edge, error) {
	if len(from) == 0 {
		return nil, nil
	}
	types := make([]string, len(from))
	ids := make([]string, len(from))
	for i, n := range from {
		types[i], ids[i] = n.Type, n.ID
	}
	rows, err := q.Query(ctx, `SELECT a.src_type, a.src_id, a.rel, a.dst_type, a.dst_id, a.n,
			a.weight * power(0.5, GREATEST(0, extract(epoch FROM $3::timestamptz - a.last_at)) / 86400 / $4)
		FROM assoc a JOIN unnest($5::text[], $2::text[]) AS f(t, id) ON a.src_type = f.t AND a.src_id = f.id
		WHERE a.household_id = $1 AND a.n > 0
		ORDER BY 7 DESC, a.dst_id`, hh, ids, now, HalfLifeDays, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.SrcType, &e.SrcID, &e.Rel, &e.DstType, &e.DstID, &e.N, &e.W); err != nil {
			return nil, err
		}
		if e.W > 0.001 {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// Decay is a weight w last counted age ago, as of now.
func Decay(w float64, age time.Duration) float64 {
	if age < 0 {
		age = 0
	}
	return w * math.Pow(0.5, age.Hours()/24/HalfLifeDays)
}

// Filed reports whether the payee has any filed answer in the graph.
func Filed(edges []Edge, merchant string) bool {
	for _, e := range edges {
		if e.SrcType == "merchant" && e.SrcID == merchant && e.Rel == "filed" {
			return true
		}
	}
	return false
}

// Usual: how often a payee was split or put in a plan, as a share (0..1) of its filed weight, for
// ordering the transaction page's editors.
func Usual(ctx context.Context, q db.Q, hh int64, merchant string, now time.Time) (map[string]float64, error) {
	out := map[string]float64{}
	if merchant == "" {
		return out, nil
	}
	edges, err := Edges(ctx, q, hh, []Node{{"merchant", merchant}}, now)
	if err != nil {
		return nil, err
	}
	var total, split, plan float64
	for _, e := range edges {
		if e.Rel != "filed" {
			continue
		}
		switch e.DstType {
		case "category":
			total += e.W
		case "group", "person":
			split = math.Max(split, e.W)
		case "plan":
			plan += e.W
		}
	}
	if total > 0 {
		out["split"] = math.Min(1, split/total)
		out["plan"] = math.Min(1, plan/total)
	}
	return out, nil
}
