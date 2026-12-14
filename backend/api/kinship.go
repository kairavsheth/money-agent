package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/kin"
)

// kinRoutes: who members are to each other (migration 330, backend/kin). Relations are read from
// the caller's side; a member sets their own side, the admin may set anyone's. Nicknames are the
// whole family's and anyone may edit them. Run on the owner role, scoped to the caller's household.
func (s *Server) kinRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /family", s.system(s.getFamily))
	mux.HandleFunc("PUT /family/members/{id}/relation", s.system(s.setRelation))
	mux.HandleFunc("PUT /family/members/{id}/nicknames", s.system(s.setNicknames))
	mux.HandleFunc("POST /family/members/{id}/reply", s.system(s.relationReply))
}

// RelationChoice is one relation the app offers to pick.
type RelationChoice struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// FamilyView is GET /family: everyone, with who they are to the caller and who the caller is to them.
type FamilyView struct {
	Me        int64            `json:"me"`
	IsAdmin   bool             `json:"is_admin"`
	Members   []kin.Member     `json:"members"`
	Relations []RelationChoice `json:"relations"`
}

func relationChoices() []RelationChoice {
	out := make([]RelationChoice, 0, len(kin.Order))
	for _, k := range kin.Order {
		out = append(out, RelationChoice{k, kin.Labels[k]})
	}
	return out
}

func (s *Server) familyView(ctx context.Context, tx pgx.Tx, c capture.Caller) (FamilyView, error) {
	fam, err := kin.Load(ctx, tx, c.HouseholdID, c.MemberID)
	if err != nil {
		return FamilyView{}, err
	}
	v := FamilyView{Me: c.MemberID, Members: fam.Members, Relations: relationChoices()}
	if me, ok := fam.Get(c.MemberID); ok {
		v.IsAdmin = me.Role == "admin"
	}
	return v, nil
}

func (s *Server) getFamily(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	v, err := s.familyView(ctx, tx, c)
	return 200, v, err
}

// setRelation: PUT /family/members/{id}/relation {relation, called?, for_member_id?}: member id is
// the caller's <relation> ("" removes it). for_member_id (admin only) sets another member's side,
// for a parent who won't open the app.
func (s *Server) setRelation(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	other, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Relation    string `json:"relation"`
		Called      string `json:"called"`
		ForMemberID *int64 `json:"for_member_id"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	speaker, by := c.MemberID, "member"
	if req.ForMemberID != nil && *req.ForMemberID != c.MemberID {
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM member WHERE id = $1 AND household_id = $2`, c.MemberID, c.HouseholdID).Scan(&role); err != nil {
			return 0, nil, err
		}
		if role != "admin" {
			return 0, nil, apiErr{403, "only the admin sets relations for someone else"}
		}
		speaker, by = *req.ForMemberID, "admin"
	}
	if err := kin.Set(ctx, tx, c.HouseholdID, speaker, other, strings.TrimSpace(req.Relation), req.Called, by); err != nil {
		return 0, nil, err
	}
	v, err := s.familyView(ctx, tx, c)
	return 200, v, err
}

func (s *Server) setNicknames(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Nicknames []string `json:"nicknames"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if err := kin.SetNicknames(ctx, tx, c.HouseholdID, id, req.Nicknames); err != nil {
		return 0, nil, err
	}
	v, err := s.familyView(ctx, tx, c)
	return 200, v, err
}

// relationReply: words on the "Who is Nitin to you?" card ("my dad", "father-in-law", "I call him
// Bade Papa, he's my uncle"). A relation word sets it; "call him X" keeps X as the caller's own name.
func (s *Server) relationReply(ctx context.Context, tx pgx.Tx, c capture.Caller, r *http.Request) (int, any, error) {
	other, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	text := strings.TrimSpace(req.Text)
	if text == "" || len(text) > 300 {
		return 0, nil, bad("say how you're related (at most 300 characters)")
	}
	rel, called := readRelation(text)
	if rel == "" {
		return 200, Reply{Question: "How are you related? Say it like “my dad”, “sister-in-law” or “friend”."}, nil
	}
	if err := kin.Set(ctx, tx, c.HouseholdID, c.MemberID, other, rel, called, "member"); err != nil {
		return 0, nil, err
	}
	fam, err := kin.Load(ctx, tx, c.HouseholdID, c.MemberID)
	if err != nil {
		return 0, nil, err
	}
	m, _ := fam.Get(other)
	done := "Saved: " + m.Name + " is your " + strings.ToLower(kin.Labels[rel])
	if called != "" {
		done += ", “" + called + "” to you"
	}
	return 200, Reply{Filed: true, Done: done}, nil
}

// readRelation finds a relation word or phrase in a sentence, and a name after "call him/her/them".
func readRelation(text string) (rel, called string) {
	low := strings.ToLower(text)
	if i := strings.Index(low, "call "); i >= 0 {
		rest := strings.Fields(text[i+5:])
		if len(rest) > 1 {
			switch strings.ToLower(rest[0]) {
			case "him", "her", "them":
				rest = rest[1:]
				end := len(rest)
				for j, w := range rest {
					if strings.ContainsAny(w, ",.;") || j == 3 {
						end = j + 1
						break
					}
				}
				called = strings.Trim(strings.Join(rest[:end], " "), ",.; ")
			}
		}
	}
	words := strings.Fields(strings.NewReplacer(",", " ", ".", " ", "'s", "", "’s", "").Replace(low))
	for n := 3; n >= 1; n-- {
		for i := 0; i+n <= len(words); i++ {
			if r := kin.RelationOf(strings.Join(words[i:i+n], " ")); r != "" && !(n == 1 && len(words[i]) <= 2) {
				return r, called
			}
		}
	}
	if called != "" {
		if r := kin.RelationOf(called); r != "" {
			return r, called
		}
	}
	return "", called
}

// relationCards: "Who is Nitin to you?" for members the caller hasn't placed yet, at most two at a
// time. When the other side is known ("Nitin said you're his son") the answer is one sure chip.
func relationCards(fam kin.Family, now time.Time) []home.Card {
	var out []home.Card
	for _, m := range fam.Missing() {
		if len(out) == 2 {
			break
		}
		path := fmt.Sprintf("/family/members/%d", m.ID)
		c := home.Card{ID: "kin:" + strconv.FormatInt(m.ID, 10), Kind: "family_relation", Tag: "Family", At: now,
			Title: "Who is " + m.Name + " to you?"}
		var keys []string
		switch {
		case m.Relation != "":
			// A guess from what they said about the caller: confirm it in one tap.
			keys = []string{m.Relation}
			if alts := neutralAlts[m.Relation]; alts != nil {
				keys = alts
			}
			c.Body = "From what " + m.Name + " said about you. So “" + strings.ToLower(kin.Labels[keys[0]]) + "” in a reply or a question means them."
		default:
			keys = []string{"dad", "mom"}
			c.Body = "Then you can say “Dad paid” or “for Mom” and the app knows who you mean."
		}
		for i, k := range keys {
			c.Actions = append(c.Actions, home.Action{Label: kin.Labels[k], Primary: i == 0 && len(keys) == 1, Type: home.Call,
				Method: "PUT", Path: path + "/relation", Body: map[string]any{"relation": k},
				Done: "Saved: " + m.Name + " is your " + strings.ToLower(kin.Labels[k]), Clears: true})
		}
		c.Actions = append(c.Actions,
			home.Action{Label: "Something else", Type: home.Open, Page: "family"},
			home.Action{Label: "Later", Type: home.Snooze, Hours: 72})
		c.Reply = &home.Reply{Method: "POST", Path: path + "/reply", Placeholder: "Or say it: “my dad”, “father-in-law”, “call him Bade Papa”"}
		out = append(out, c)
	}
	return out
}

// neutralAlts: a derived either-gender relation becomes the two gendered chips.
var neutralAlts = map[string][]string{
	"parent": {"dad", "mom"}, "child": {"son", "daughter"}, "sibling": {"brother", "sister"},
	"spouse": {"husband", "wife"}, "grandparent": {"grandpa", "grandma"}, "grandchild": {"grandson", "granddaughter"},
}
