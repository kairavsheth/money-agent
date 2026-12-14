package kin

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/testdb"
)

// Kairav (1) with dad Nitin (2), mom Rekha (3) and wife Priya (4).
func kairav() Family {
	return Family{Me: 1, Members: []Member{
		{ID: 1, Name: "Kairav Sheth"},
		{ID: 2, Name: "Nitin Sheth", Relation: "dad", SetBy: "member", Nicknames: []string{"Nitinbhai"}},
		{ID: 3, Name: "Rekha", Relation: "mom", SetBy: "member"},
		{ID: 4, Name: "Priya", Relation: "wife", SetBy: "member", Called: "Pri"},
	}}
}

func ids(ms []Member) []int64 {
	var out []int64
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

func TestResolveFromSpeaker(t *testing.T) {
	f := kairav()
	for word, want := range map[string]int64{
		"dad": 2, "Papa": 2, "my father": 2, "pitaji": 2, "Dad's": 2, "nitin": 2, "Nitin Sheth": 2, "nitinbhai": 2,
		"mom": 3, "mummy": 3, "maa": 3, "wife": 4, "biwi": 4, "pri": 4, "priya": 4, "me": 1, "kairav": 1,
	} {
		got := f.One(word)
		if got == nil || got.ID != want {
			t.Errorf("%q: got %v, want %d", word, got, want)
		}
	}
	for _, word := range []string{"brother", "rohan", "", "uncle"} {
		if got := f.Resolve(word); len(got) != 0 {
			t.Errorf("%q: want nobody, got %v", word, ids(got))
		}
	}
	// "parent" fits both.
	if got := f.Resolve("parent"); len(got) != 2 {
		t.Errorf("parent: want 2, got %v", ids(got))
	}

	// The same word from Nitin's side: "dad" isn't Nitin, and "son" is Kairav.
	n := Family{Me: 2, Members: []Member{
		{ID: 1, Name: "Kairav Sheth", Relation: "son", SetBy: "derived"},
		{ID: 2, Name: "Nitin Sheth"},
		{ID: 3, Name: "Rekha", Relation: "wife", SetBy: "member"},
	}}
	if got := n.Resolve("dad"); len(got) != 0 {
		t.Errorf("Nitin's dad: want nobody, got %v", ids(got))
	}
	if got := n.One("beta"); got == nil || got.ID != 1 {
		t.Errorf("Nitin's beta: got %v", got)
	}
	if got := n.One("child"); got == nil || got.ID != 1 {
		t.Errorf("Nitin's child: got %v", got)
	}
}

func TestResolveNeutralAndLegacy(t *testing.T) {
	// Only the neutral side is known ("parent"): "dad" still finds the one parent.
	f := Family{Me: 1, Members: []Member{{ID: 1, Name: "Kairav"}, {ID: 2, Name: "Nitin", Relation: "parent", SetBy: "derived"}}}
	if got := f.One("dad"); got == nil || got.ID != 2 {
		t.Errorf("dad via parent: got %v", got)
	}
	// Nothing set: a member whose name is a relation word still works.
	g := Family{Me: 1, Members: []Member{{ID: 1, Name: "Kairav"}, {ID: 2, Name: "Papa"}}}
	if got := g.One("dad"); got == nil || got.ID != 2 {
		t.Errorf("legacy dad: got %v", got)
	}
	// Two "dad"s (an admin set both): ambiguous.
	h := Family{Me: 1, Members: []Member{{ID: 1, Name: "K"}, {ID: 2, Name: "A", Relation: "dad"}, {ID: 3, Name: "B", Relation: "dad"}}}
	if got := h.Resolve("papa"); len(got) != 2 {
		t.Errorf("two dads: got %v", ids(got))
	}
}

func TestMentions(t *testing.T) {
	f := kairav()
	got, amb := f.Mentions("Dad pays it, my wife does the gas")
	if len(amb) != 0 || len(got) != 2 || got[0].ID != 2 || got[1].ID != 4 {
		t.Errorf("mentions: %v %v", ids(got), amb)
	}
	got, _ = f.Mentions("I pay it")
	if len(got) != 0 {
		t.Errorf("I is not a mention: %v", ids(got))
	}
}

func TestInverse(t *testing.T) {
	for _, c := range []struct{ rel, g, want string }{
		{"dad", "m", "son"}, {"dad", "f", "daughter"}, {"dad", "", "child"}, {"wife", "m", "husband"},
		{"son", "f", "mom"}, {"uncle", "", ""}, {"cousin", "", "cousin"}, {"grandma", "m", "grandson"},
	} {
		if got := Inverse(c.rel, c.g); got != c.want {
			t.Errorf("Inverse(%s,%s) = %q, want %q", c.rel, c.g, got, c.want)
		}
	}
	for w, want := range map[string]string{"father-in-law": "father_in_law", "my Bhabhi": "sister_in_law", "Papa": "dad", "x": ""} {
		if got := RelationOf(w); got != want {
			t.Errorf("RelationOf(%q) = %q, want %q", w, got, want)
		}
	}
}

func TestSetAndDerive(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	var hh, k, n, r int64
	err := d.Sys.QueryRow(ctx, `INSERT INTO household (name) VALUES ('Sheth') RETURNING id`).Scan(&hh)
	if err != nil {
		t.Fatal(err)
	}
	add := func(name string) int64 {
		var id int64
		if err := d.Sys.QueryRow(ctx, `INSERT INTO member (household_id, display_name, role) VALUES ($1, $2, 'member') RETURNING id`, hh, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	k, n, r = add("Kairav"), add("Nitin"), add("Rekha")
	q := d.Sys
	// Kairav: Nitin is my dad. Nitin's side is derived as "child" (Kairav's gender unknown).
	if err := Set(ctx, q, hh, k, n, "papa", "", "member"); err != nil {
		t.Fatal(err)
	}
	fam, err := Load(ctx, q, hh, n)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := fam.Get(k); m.Relation != "child" || m.SetBy != "derived" {
		t.Fatalf("Nitin's side: %+v", m)
	}
	// Rekha says Kairav is her son: Kairav is male now, so Nitin's derived side becomes "son".
	if err := Set(ctx, q, hh, r, k, "son", "", "member"); err != nil {
		t.Fatal(err)
	}
	fam, _ = Load(ctx, q, hh, n)
	if m, _ := fam.Get(k); m.Relation != "son" {
		t.Fatalf("Nitin's side after Rekha: %+v", m)
	}
	// Kairav's side of Rekha was derived from hers: "parent" (Rekha's gender unknown to the data).
	fam, _ = Load(ctx, q, hh, k)
	if m, _ := fam.Get(r); m.Relation != "parent" || m.SetBy != "derived" {
		t.Fatalf("Kairav's side of Rekha: %+v", m)
	}
	if got := fam.One("dad"); got == nil || got.ID != n {
		t.Fatalf("Kairav's dad: %v", got)
	}
	if len(fam.Missing()) != 1 {
		t.Fatalf("Kairav still has to place Rekha: %v", fam.Missing())
	}
	// Nitin says it himself; a later derivation never overwrites it.
	if err := Set(ctx, q, hh, n, k, "son", "Kaku", "member"); err != nil {
		t.Fatal(err)
	}
	if err := Set(ctx, q, hh, k, n, "dad", "", "member"); err != nil {
		t.Fatal(err)
	}
	fam, _ = Load(ctx, q, hh, n)
	if m, _ := fam.Get(k); m.SetBy != "member" || m.Called != "Kaku" {
		t.Fatalf("Nitin's own side kept: %+v", m)
	}
	if err := SetNicknames(ctx, q, hh, n, []string{"Nitinbhai", " nitinbhai ", ""}); err != nil {
		t.Fatal(err)
	}
	fam, _ = Load(ctx, q, hh, k)
	if got := fam.One("Nitinbhai"); got == nil || got.ID != n {
		t.Fatalf("nickname: %v", got)
	}
	// Members read relations under row-level security.
	err = db.AsMember(ctx, d.App, hh, k, func(tx pgx.Tx) error {
		f, err := Load(ctx, tx, hh, k)
		if err != nil {
			return err
		}
		if got := f.One("papa"); got == nil || got.ID != n {
			t.Errorf("as member: %v", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Set(ctx, q, hh, k, k, "dad", "", "member"); err == nil {
		t.Fatal("self relation accepted")
	}
}
