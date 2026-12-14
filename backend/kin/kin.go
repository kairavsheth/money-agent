// Package kin knows who household members are to each other, so "dad", "my wife" or a nickname
// means the right member from the speaker's side (Kairav, 2026-12-14). Nitin is Kairav's dad, and
// Kairav is Nitin's son: a relation is stored per speaker (member_relation, migration 330), and
// setting one side writes the other when it can be worked out.
package kin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/db"
)

var ErrInvalid = errors.New("invalid relation")

// Words maps each relation to the words people say for it (English and common Hindi/Gujarati/Marathi
// forms). The first word is the label shown ("Dad"). "mama" is left out on purpose: it is mom in
// English and a maternal uncle in Hindi.
var Words = map[string][]string{
	"dad":             {"dad", "papa", "father", "daddy", "pappa", "pitaji", "papaji", "abba", "baba", "pops", "bapuji"},
	"mom":             {"mom", "mummy", "mum", "mumma", "mother", "maa", "ma", "mommy", "amma", "ammi", "aai", "mummyji", "mataji"},
	"parent":          {"parent"},
	"son":             {"son", "beta"},
	"daughter":        {"daughter", "beti"},
	"child":           {"child", "kid"},
	"brother":         {"brother", "bhai", "bhaiya", "bro", "dada bhai", "veer"},
	"sister":          {"sister", "didi", "behen", "sis", "bena"},
	"sibling":         {"sibling"},
	"husband":         {"husband", "hubby", "pati"},
	"wife":            {"wife", "wifey", "patni", "biwi", "bayko"},
	"spouse":          {"spouse", "partner"},
	"grandpa":         {"grandpa", "grandfather", "dada", "nana", "dadaji", "nanaji", "ajoba"},
	"grandma":         {"grandma", "grandmother", "dadi", "nani", "dadiji", "naniji", "aaji", "ba"},
	"grandparent":     {"grandparent"},
	"grandson":        {"grandson", "pota", "nati"},
	"granddaughter":   {"granddaughter", "poti", "natin"},
	"grandchild":      {"grandchild"},
	"uncle":           {"uncle", "chacha", "chachu", "kaka", "mamu", "mamaji", "fufa", "masa", "mausa", "tauji"},
	"aunt":            {"aunt", "aunty", "auntie", "chachi", "kaki", "mami", "bua", "foi", "masi", "mausi", "taiji", "kaku"},
	"nephew":          {"nephew", "bhatija", "bhanja"},
	"niece":           {"niece", "bhatiji", "bhanji"},
	"cousin":          {"cousin"},
	"father_in_law":   {"father in law", "father-in-law", "sasur", "sasurji"},
	"mother_in_law":   {"mother in law", "mother-in-law", "saas", "saasu"},
	"son_in_law":      {"son in law", "son-in-law", "damad", "jamai", "jamai raja"},
	"daughter_in_law": {"daughter in law", "daughter-in-law", "bahu", "vahu"},
	"brother_in_law":  {"brother in law", "brother-in-law", "jiju", "jija", "jijaji", "saala", "devar", "jeth", "banevi"},
	"sister_in_law":   {"sister in law", "sister-in-law", "bhabhi", "saali", "sali", "nanad", "jethani", "devrani", "vahini"},
	"friend":          {"friend", "dost"},
	"other":           {"relative", "other"},
}

// Labels are what the app shows for each relation.
var Labels = map[string]string{
	"dad": "Dad", "mom": "Mom", "parent": "Parent", "son": "Son", "daughter": "Daughter", "child": "Child",
	"brother": "Brother", "sister": "Sister", "sibling": "Sibling", "husband": "Husband", "wife": "Wife", "spouse": "Spouse",
	"grandpa": "Grandpa", "grandma": "Grandma", "grandparent": "Grandparent", "grandson": "Grandson",
	"granddaughter": "Granddaughter", "grandchild": "Grandchild", "uncle": "Uncle", "aunt": "Aunt", "nephew": "Nephew",
	"niece": "Niece", "cousin": "Cousin", "father_in_law": "Father-in-law", "mother_in_law": "Mother-in-law",
	"son_in_law": "Son-in-law", "daughter_in_law": "Daughter-in-law", "brother_in_law": "Brother-in-law",
	"sister_in_law": "Sister-in-law", "friend": "Friend", "other": "Relative",
}

// Order is how the app lists relations to pick from.
var Order = []string{"dad", "mom", "son", "daughter", "brother", "sister", "husband", "wife", "grandpa", "grandma",
	"grandson", "granddaughter", "uncle", "aunt", "nephew", "niece", "cousin", "father_in_law", "mother_in_law",
	"son_in_law", "daughter_in_law", "brother_in_law", "sister_in_law", "parent", "child", "sibling", "spouse",
	"grandparent", "grandchild", "friend", "other"}

// gender of the person a relation names: m, f or "" (either).
var gender = map[string]string{
	"dad": "m", "son": "m", "brother": "m", "husband": "m", "grandpa": "m", "grandson": "m", "uncle": "m", "nephew": "m",
	"father_in_law": "m", "son_in_law": "m", "brother_in_law": "m",
	"mom": "f", "daughter": "f", "sister": "f", "wife": "f", "grandma": "f", "granddaughter": "f", "aunt": "f", "niece": "f",
	"mother_in_law": "f", "daughter_in_law": "f", "sister_in_law": "f",
}

// neutral is the either-gender relation a gendered one falls back to ("dad" finds a "parent").
var neutral = map[string]string{
	"dad": "parent", "mom": "parent", "son": "child", "daughter": "child", "brother": "sibling", "sister": "sibling",
	"husband": "spouse", "wife": "spouse", "grandpa": "grandparent", "grandma": "grandparent", "grandson": "grandchild",
	"granddaughter": "grandchild",
}

// inverse: if B is A's <key>, A is B's {male, female, unknown}. An empty word means it can't be
// worked out without knowing A's gender (the other side is then asked, not guessed).
var inverse = map[string][3]string{
	"dad": {"son", "daughter", "child"}, "mom": {"son", "daughter", "child"}, "parent": {"son", "daughter", "child"},
	"son": {"dad", "mom", "parent"}, "daughter": {"dad", "mom", "parent"}, "child": {"dad", "mom", "parent"},
	"brother": {"brother", "sister", "sibling"}, "sister": {"brother", "sister", "sibling"}, "sibling": {"brother", "sister", "sibling"},
	"husband": {"husband", "wife", "spouse"}, "wife": {"husband", "wife", "spouse"}, "spouse": {"husband", "wife", "spouse"},
	"grandpa": {"grandson", "granddaughter", "grandchild"}, "grandma": {"grandson", "granddaughter", "grandchild"},
	"grandparent": {"grandson", "granddaughter", "grandchild"},
	"grandson":    {"grandpa", "grandma", "grandparent"}, "granddaughter": {"grandpa", "grandma", "grandparent"},
	"grandchild": {"grandpa", "grandma", "grandparent"},
	"uncle":      {"nephew", "niece", ""}, "aunt": {"nephew", "niece", ""},
	"nephew": {"uncle", "aunt", ""}, "niece": {"uncle", "aunt", ""},
	"cousin": {"cousin", "cousin", "cousin"}, "friend": {"friend", "friend", "friend"},
	"father_in_law": {"son_in_law", "daughter_in_law", ""}, "mother_in_law": {"son_in_law", "daughter_in_law", ""},
	"son_in_law": {"father_in_law", "mother_in_law", ""}, "daughter_in_law": {"father_in_law", "mother_in_law", ""},
	"brother_in_law": {"brother_in_law", "sister_in_law", ""}, "sister_in_law": {"brother_in_law", "sister_in_law", ""},
}

// Inverse is what the speaker is to the other person, given the speaker's gender (m, f or "").
func Inverse(relation, speakerGender string) string {
	x, ok := inverse[relation]
	if !ok {
		return ""
	}
	switch speakerGender {
	case "m":
		return x[0]
	case "f":
		return x[1]
	}
	return x[2]
}

// Genders the inverse could take for an unknown speaker gender (e.g. son and daughter for "dad").
func InverseChoices(relation string) []string {
	x, ok := inverse[relation]
	if !ok {
		return nil
	}
	if x[0] == x[1] {
		return []string{x[0]}
	}
	return []string{x[0], x[1]}
}

// RelationOf reads a word or phrase ("papa", "my father-in-law", "bhabhi") as a relation key; "" when
// it names none.
func RelationOf(word string) string {
	w := norm(word)
	if w == "" {
		return ""
	}
	if _, ok := Words[w]; ok {
		return w
	}
	for k, list := range Words {
		for _, x := range list {
			if norm(x) == w {
				return k
			}
		}
	}
	return ""
}

var (
	spaceRe = regexp.MustCompile(`[\s\-_]+`)
	possRe  = regexp.MustCompile(`(?:'s|’s|s')$`)
)

// norm lower-cases, folds hyphens and drops "my", "our" and a possessive.
func norm(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, ".,!?\"'“”‘’")
	s = possRe.ReplaceAllString(s, "")
	s = spaceRe.ReplaceAllString(s, " ")
	for _, p := range []string{"my ", "our ", "mere ", "meri ", "mera ", "maara ", "maari "} {
		s = strings.TrimPrefix(s, p)
	}
	return strings.TrimSpace(s)
}

// Member is one household member as the speaker sees them.
type Member struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Role      string   `json:"role,omitempty"`
	Nicknames []string `json:"nicknames"`
	// Relation is who they are to the speaker ("dad"); Called is the speaker's own name for them.
	Relation string `json:"relation,omitempty"`
	Called   string `json:"called,omitempty"`
	// SetBy: member, admin or derived (worked out from the other side).
	SetBy string `json:"set_by,omitempty"`
	// TheirRelation is who the speaker is to them, as they (or the inverse) say.
	TheirRelation string `json:"their_relation,omitempty"`
}

// Label is how the speaker would call them: "Dad", their own name for them, else the member's name.
func (m Member) Label() string {
	if m.Called != "" {
		return m.Called
	}
	if l, ok := Labels[m.Relation]; ok && m.Relation != "friend" && m.Relation != "other" {
		return l
	}
	return m.Name
}

// Family is the household seen from one member.
type Family struct {
	Me      int64
	Members []Member // everyone, the speaker included (their Relation empty)
}

// Load reads every member of household hh with their relation to speaker me. q may run as the
// member (member_relation is readable household-wide) or as the system.
func Load(ctx context.Context, q db.Q, hh, me int64) (Family, error) {
	f := Family{Me: me}
	rows, err := q.Query(ctx, `SELECT m.id, m.display_name, m.role, m.nicknames,
		  COALESCE(r.relation, ''), COALESCE(r.called, ''), COALESCE(r.set_by, ''), COALESCE(t.relation, '')
		FROM member m
		LEFT JOIN member_relation r ON r.member_id = $2 AND r.other_member_id = m.id
		LEFT JOIN member_relation t ON t.member_id = m.id AND t.other_member_id = $2
		WHERE m.household_id = $1 ORDER BY m.id = $2 DESC, m.id`, hh, me)
	if err != nil {
		return f, err
	}
	f.Members, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Member, error) {
		var m Member
		err := r.Scan(&m.ID, &m.Name, &m.Role, &m.Nicknames, &m.Relation, &m.Called, &m.SetBy, &m.TheirRelation)
		if m.Nicknames == nil {
			m.Nicknames = []string{}
		}
		return m, err
	})
	return f, err
}

// Get returns the member with id.
func (f Family) Get(id int64) (Member, bool) {
	for _, m := range f.Members {
		if m.ID == id {
			return m, true
		}
	}
	return Member{}, false
}

// Resolve finds the members a spoken word means from the speaker's side: "me", a relation ("dad",
// "papa", "my wife"), the speaker's own name for someone, a nickname, or a name (full or first).
// Several hits mean it is ambiguous: ask which one. None: not a household member.
func (f Family) Resolve(word string) []Member {
	w := norm(word)
	if w == "" {
		return nil
	}
	switch w {
	case "me", "i", "myself", "mine", "main", "mai", "mujhe":
		if m, ok := f.Get(f.Me); ok {
			return []Member{m}
		}
	}
	var hits []Member
	add := func(m Member) {
		for _, h := range hits {
			if h.ID == m.ID {
				return
			}
		}
		hits = append(hits, m)
	}
	others := func(ok func(Member) bool) {
		for _, m := range f.Members {
			if m.ID != f.Me && ok(m) {
				add(m)
			}
		}
	}
	nameHit := func(m Member, x string) bool {
		n := norm(m.Name)
		if n == x || firstWord(n) == x {
			return true
		}
		for _, k := range m.Nicknames {
			if norm(k) == x {
				return true
			}
		}
		return false
	}
	// The speaker's own name for someone, then names and nicknames, then relations.
	others(func(m Member) bool { return m.Called != "" && norm(m.Called) == w })
	if len(hits) > 0 {
		return hits
	}
	for _, m := range f.Members {
		if nameHit(m, w) {
			add(m)
		}
	}
	if len(hits) > 0 {
		return hits
	}
	if rel := RelationOf(w); rel != "" {
		others(func(m Member) bool { return m.Relation == rel })
		if len(hits) == 0 && neutral[rel] != "" {
			others(func(m Member) bool { return m.Relation == neutral[rel] })
		}
		if len(hits) == 0 {
			// A neutral word finds either gender ("parent" finds dad and mom).
			others(func(m Member) bool { return m.Relation != "" && neutral[m.Relation] == rel })
		}
		if len(hits) > 0 {
			return hits
		}
	}
	// Before anyone set relations: a member whose name is itself a relation word ("Papa").
	if rel := RelationOf(w); rel != "" {
		for _, x := range Words[rel] {
			for _, m := range f.Members {
				if m.ID != f.Me && m.Relation == "" && nameHit(m, norm(x)) {
					add(m)
				}
			}
		}
	}
	return hits
}

// One is Resolve when exactly one member fits.
func (f Family) One(word string) *Member {
	h := f.Resolve(word)
	if len(h) != 1 {
		return nil
	}
	return &h[0]
}

// Mentions finds the members named anywhere in a sentence ("dad pays it", "for my father in law"),
// in order of first mention, each phrase resolved from the speaker's side. ambiguous lists phrases
// that fit several members.
func (f Family) Mentions(text string) (found []Member, ambiguous []string) {
	toks := strings.Fields(norm(" " + strings.ToLower(text)))
	for i := range toks {
		toks[i] = strings.Trim(toks[i], ".,!?\"'“”‘’():;")
		toks[i] = possRe.ReplaceAllString(toks[i], "")
	}
	seen := map[int64]bool{}
	for i := 0; i < len(toks); i++ {
		for n := 4; n >= 1; n-- {
			if i+n > len(toks) {
				continue
			}
			phrase := strings.Join(toks[i:i+n], " ")
			if skipWord[phrase] {
				continue
			}
			h := f.Resolve(phrase)
			if len(h) == 0 {
				continue
			}
			if len(h) > 1 {
				ambiguous = append(ambiguous, phrase)
			} else if !seen[h[0].ID] {
				seen[h[0].ID] = true
				found = append(found, h[0])
			}
			i += n - 1
			break
		}
	}
	return
}

// skipWord: words that are "me" for Resolve but too common in a sentence to mean the speaker.
var skipWord = map[string]bool{"i": true, "me": true, "main": true, "mai": true, "mine": true, "myself": true, "mujhe": true, "ma": true, "ba": true, "partner": true, "other": true, "kid": true}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}

// genderOf works out a member's gender from what others (members, not derived rows) call them.
func genderOf(ctx context.Context, q db.Q, id int64) (string, error) {
	rows, err := q.Query(ctx, `SELECT relation FROM member_relation WHERE other_member_id = $1 AND set_by <> 'derived'`, id)
	if err != nil {
		return "", err
	}
	rels, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	g := ""
	for _, r := range rels {
		if x := gender[r]; x != "" {
			if g != "" && g != x {
				return "", nil
			}
			g = x
		}
	}
	return g, nil
}

// Set records that other is speaker's <relation> (by is "member" when the speaker said it, "admin"
// when the admin set it for them). It also writes the other side when it can be worked out and that
// side hasn't been said by anyone; a side already derived is refined as genders become known.
// relation "" removes the speaker's side (and a derived other side). q must be the system role.
func Set(ctx context.Context, q db.Q, hh, speaker, other int64, relation, called, by string) error {
	if speaker == other {
		return fmt.Errorf("%w: a member can't be related to themselves", ErrInvalid)
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM member WHERE household_id = $1 AND id IN ($2, $3)`, hh, speaker, other).Scan(&n); err != nil {
		return err
	}
	if n != 2 {
		return fmt.Errorf("%w: not both members of this household", ErrInvalid)
	}
	called = strings.TrimSpace(called)
	if len(called) > 40 {
		return fmt.Errorf("%w: a name of at most 40 characters", ErrInvalid)
	}
	if relation == "" {
		if _, err := q.Exec(ctx, `DELETE FROM member_relation WHERE member_id = $1 AND other_member_id = $2`, speaker, other); err != nil {
			return err
		}
		_, err := q.Exec(ctx, `DELETE FROM member_relation WHERE member_id = $1 AND other_member_id = $2 AND set_by = 'derived'`, other, speaker)
		return err
	}
	if _, ok := Labels[relation]; !ok {
		if r := RelationOf(relation); r != "" {
			relation = r
		} else {
			return fmt.Errorf("%w: unknown relation %q", ErrInvalid, relation)
		}
	}
	var calledArg any
	if called != "" && RelationOf(called) != relation {
		calledArg = called
	}
	if _, err := q.Exec(ctx, `INSERT INTO member_relation (household_id, member_id, other_member_id, relation, called, set_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (member_id, other_member_id) DO UPDATE SET relation = EXCLUDED.relation,
		  called = COALESCE(EXCLUDED.called, CASE WHEN member_relation.relation = EXCLUDED.relation THEN member_relation.called END),
		  set_by = EXCLUDED.set_by, updated_at = now()`, hh, speaker, other, relation, calledArg, by); err != nil {
		return err
	}
	return Derive(ctx, q, hh)
}

// Derive fills in (and refines) every other side that can be worked out, across the household: a
// derived row never overrides what someone said. Run after any change, since one answer can tell
// a member's gender and so sharpen other derived rows ("child" becomes "son").
func Derive(ctx context.Context, q db.Q, hh int64) error {
	rows, err := q.Query(ctx, `SELECT member_id, other_member_id, relation FROM member_relation
		WHERE household_id = $1 AND set_by <> 'derived' ORDER BY member_id, other_member_id`, hh)
	if err != nil {
		return err
	}
	type rel struct {
		a, b int64
		r    string
	}
	said, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rel, error) {
		var x rel
		return x, r.Scan(&x.a, &x.b, &x.r)
	})
	if err != nil {
		return err
	}
	saidPair := map[[2]int64]bool{}
	for _, x := range said {
		saidPair[[2]int64{x.a, x.b}] = true
	}
	genders := map[int64]string{}
	for _, x := range said {
		if saidPair[[2]int64{x.b, x.a}] {
			continue
		}
		g, ok := genders[x.a]
		if !ok {
			if g, err = genderOf(ctx, q, x.a); err != nil {
				return err
			}
			genders[x.a] = g
		}
		inv := Inverse(x.r, g)
		if inv == "" {
			continue
		}
		if _, err := q.Exec(ctx, `INSERT INTO member_relation (household_id, member_id, other_member_id, relation, set_by)
			VALUES ($1, $2, $3, $4, 'derived')
			ON CONFLICT (member_id, other_member_id) DO UPDATE SET relation = EXCLUDED.relation, updated_at = now()
			WHERE member_relation.set_by = 'derived' AND member_relation.relation <> EXCLUDED.relation`, hh, x.b, x.a, inv); err != nil {
			return err
		}
	}
	return nil
}

// SetNicknames replaces the names the whole family uses for member id (at most 6, 30 characters each).
func SetNicknames(ctx context.Context, q db.Q, hh, id int64, names []string) error {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		k := strings.ToLower(n)
		if n == "" || seen[k] {
			continue
		}
		if len(n) > 30 {
			return fmt.Errorf("%w: a nickname of at most 30 characters", ErrInvalid)
		}
		seen[k] = true
		out = append(out, n)
	}
	if len(out) > 6 {
		return fmt.Errorf("%w: at most 6 nicknames", ErrInvalid)
	}
	if out == nil {
		out = []string{}
	}
	sort.Strings(out)
	tag, err := q.Exec(ctx, `UPDATE member SET nicknames = $3 WHERE household_id = $1 AND id = $2`, hh, id, out)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("%w: no such member", ErrInvalid)
	}
	return nil
}

// Missing lists the members the speaker hasn't said anything about yet (a derived side counts as a
// guess to confirm, so it is still listed), in household order.
func (f Family) Missing() []Member {
	var out []Member
	for _, m := range f.Members {
		if m.ID != f.Me && m.SetBy != "member" && m.SetBy != "admin" {
			out = append(out, m)
		}
	}
	return out
}

// Describe is one line per other member for the agent: "Nitin (your dad; also called Nitinbhai)".
func (f Family) Describe() []string {
	var out []string
	for _, m := range f.Members {
		s := m.Name
		var bits []string
		if m.ID == f.Me {
			bits = append(bits, "you")
		} else if m.Relation != "" {
			l := strings.ToLower(Labels[m.Relation])
			if m.SetBy == "derived" {
				l += ", not yet confirmed"
			}
			bits = append(bits, "your "+l)
		}
		if m.Called != "" {
			bits = append(bits, "you call them "+m.Called)
		}
		if len(m.Nicknames) > 0 {
			bits = append(bits, "also called "+strings.Join(m.Nicknames, ", "))
		}
		if m.Role == "admin" {
			bits = append(bits, "admin")
		}
		if len(bits) > 0 {
			s += " (" + strings.Join(bits, "; ") + ")"
		}
		out = append(out, s)
	}
	return out
}
