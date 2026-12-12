package system1

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/router"
)

// Similar payees for a payee never filed before (Kairav: embeddings only for those). Each payee's
// name is embedded once with the embed_text task and kept in merchant_embedding; a household has a
// few hundred payees, so they are compared here rather than with pgvector.

// SimilarMin is the least cosine similarity that counts as a similar payee.
const SimilarMin = 0.6

// Similar is a payee like another, with how alike they are.
type Similar struct {
	MerchantKey string
	Name        string
	Sim         float64
}

func (e *Engine) embed(ctx context.Context, hh, member int64, key, name string) ([]float32, error) {
	var have []float32
	err := e.Sys.QueryRow(ctx, `SELECT embedding FROM merchant_embedding WHERE household_id = $1 AND merchant_key = $2`, hh, key).Scan(&have)
	if err == nil {
		return have, nil
	}
	if err != pgx.ErrNoRows {
		return nil, err
	}
	if e.Models == nil || name == "" {
		return nil, nil
	}
	res, err := e.Models.Run(ctx, router.Call{HouseholdID: hh, Task: "embed_text",
		Subject: fmt.Sprintf("s1:m%d:embed", member), Input: name})
	if err != nil || len(res.Embedding) == 0 {
		return nil, err
	}
	_, err = e.Sys.Exec(ctx, `INSERT INTO merchant_embedding (household_id, merchant_key, name, embedding, model)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (household_id, merchant_key) DO NOTHING`, hh, key, name, res.Embedding, res.Model)
	return res.Embedding, err
}

// similar finds up to three filed payees like this one. Errors are not fatal: no similar payees.
func (e *Engine) similar(ctx context.Context, hh, member int64, key, name string) []Similar {
	v, err := e.embed(ctx, hh, member, key, name)
	if err != nil || len(v) == 0 {
		if err != nil {
			e.log().Warn("system1: embed payee", "err", err)
		}
		return nil
	}
	rows, err := e.Sys.Query(ctx, `SELECT me.merchant_key, me.name, me.embedding FROM merchant_embedding me
		WHERE me.household_id = $1 AND me.merchant_key <> $2 AND EXISTS (SELECT 1 FROM assoc a
		  WHERE a.household_id = me.household_id AND a.src_type = 'merchant' AND a.src_id = me.merchant_key AND a.rel = 'filed')`, hh, key)
	if err != nil {
		e.log().Warn("system1: similar payees", "err", err)
		return nil
	}
	defer rows.Close()
	var out []Similar
	for rows.Next() {
		var s Similar
		var w []float32
		if err := rows.Scan(&s.MerchantKey, &s.Name, &w); err != nil {
			return nil
		}
		if s.Sim = Cosine(v, w); s.Sim >= SimilarMin {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Sim > out[j].Sim })
	if len(out) > 3 {
		out = out[:3]
	}
	return out
}

// EmbedKnown embeds up to limit filed payees that have no embedding yet, so a new payee has
// something to be compared with. It returns how many it embedded.
func (e *Engine) EmbedKnown(ctx context.Context, hh int64, limit int) (int, error) {
	if e.Models == nil {
		return 0, nil
	}
	rows, err := e.Sys.Query(ctx, `SELECT DISTINCT ON (a.src_id) a.src_id, COALESCE(p.counterparty, a.src_id), COALESCE(p.member_id, 0)
		FROM assoc a
		LEFT JOIN LATERAL (SELECT counterparty, member_id FROM txn_proposal t WHERE t.household_id = a.household_id AND t.merchant_key = a.src_id
		  ORDER BY t.id DESC LIMIT 1) p ON true
		WHERE a.household_id = $1 AND a.src_type = 'merchant' AND a.rel = 'filed'
		  AND NOT EXISTS (SELECT 1 FROM merchant_embedding me WHERE me.household_id = a.household_id AND me.merchant_key = a.src_id)
		ORDER BY a.src_id LIMIT $2`, hh, limit)
	if err != nil {
		return 0, err
	}
	type todo struct {
		key, name string
		member    int64
	}
	var list []todo
	for rows.Next() {
		var t todo
		if err := rows.Scan(&t.key, &t.name, &t.member); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, t)
	}
	rows.Close()
	n := 0
	for _, t := range list {
		v, err := e.embed(ctx, hh, t.member, t.key, t.name)
		if err != nil {
			return n, err
		}
		if len(v) > 0 {
			n++
		}
	}
	return n, nil
}

// Cosine is the cosine similarity of two vectors (0 when either is empty or they differ in length).
func Cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
