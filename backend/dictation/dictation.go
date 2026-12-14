package dictation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/contexts"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/floats"
	"github.com/kairavsheth/money-agent/backend/inbox"
	"github.com/kairavsheth/money-agent/backend/ingest"
	"github.com/kairavsheth/money-agent/backend/ledger"
	"github.com/kairavsheth/money-agent/backend/oblig"
	"github.com/kairavsheth/money-agent/backend/people"
	"github.com/kairavsheth/money-agent/backend/splitwise"
	"github.com/kairavsheth/money-agent/backend/staff"
	"github.com/kairavsheth/money-agent/backend/storage"
)

var (
	ErrNotFound = errors.New("dictation not found")
	ErrInvalid  = errors.New("invalid dictation")
	ErrDecided  = errors.New("dictation already decided")
)

// Service runs dictation. Sys is the owner pool (proposals, floats and obligations span the
// household); App is the member pool, used to answer questions under row-level security.
type Service struct {
	Sys, App *pgxpool.Pool
	Models   Models        // nil: deterministic only
	Store    storage.Store // nil: audio is not kept
	Now      func() time.Time
	Log      *slog.Logger
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Request is one dictation: a transcript (the phone's on-device recogniser) or audio, or both.
type Request struct {
	ClientID   string     `json:"client_id,omitempty"`
	Transcript string     `json:"transcript,omitempty"`
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
	Audio      []byte     `json:"-"`
	AudioMIME  string     `json:"-"`
}

// Response is the confirm card.
type Response struct {
	ID         int64          `json:"id"`
	Status     string         `json:"status"` // done | needs_confirm | not_understood | rejected | failed
	Transcript string         `json:"transcript"`
	Intent     Intent         `json:"parsed"`
	ParsedBy   string         `json:"parsed_by,omitempty"` // parser | model | member
	Outcome    string         `json:"outcome"`
	Result     map[string]any `json:"result"`
}

// Outcomes.
const (
	OutProposal      = "proposal"
	OutLinkedCapture = "linked_capture"
	OutFloat         = "float"
	OutStaff         = "staff"
	OutPeople        = "people"
	OutObligation    = "obligation"
	OutReminder      = "reminder"
	OutAnswer        = "answer"
	OutContext       = "context_proposed"
	OutNeedsConfirm  = "needs_confirm"
	OutNotUnderstood = "not_understood"
	OutRejected      = "rejected"
	OutFailed        = "failed"
)

// Submit stores a dictation, reads it and acts on it when the reading is sure; otherwise the
// reading comes back for the phone to confirm (Confirm). Resending the same client_id answers as
// before.
func (s *Service) Submit(ctx context.Context, c capture.Caller, req Request) (Response, error) {
	if len(req.ClientID) > 100 {
		return Response{}, fmt.Errorf("%w: client_id is at most 100 characters", ErrInvalid)
	}
	req.Transcript = strings.TrimSpace(req.Transcript)
	if req.Transcript == "" && len(req.Audio) == 0 {
		return Response{}, fmt.Errorf("%w: send a transcript or audio", ErrInvalid)
	}
	if len(req.Transcript) > 2000 {
		return Response{}, fmt.Errorf("%w: transcript is at most 2000 characters", ErrInvalid)
	}
	if req.ClientID != "" {
		var id int64
		err := s.Sys.QueryRow(ctx, `SELECT id FROM dictation WHERE member_id = $1 AND client_id = $2`, c.MemberID, req.ClientID).Scan(&id)
		if err == nil {
			return s.Get(ctx, c, id)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Response{}, err
		}
	}
	var cid *string
	if req.ClientID != "" {
		cid = &req.ClientID
	}
	var id int64
	err := s.Sys.QueryRow(ctx, `INSERT INTO dictation (household_id, member_id, client_id, transcript)
		VALUES ($1, $2, $3, NULLIF($4, '')) ON CONFLICT (member_id, client_id) WHERE client_id IS NOT NULL DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, cid, ingest.Redact(req.Transcript)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := s.Sys.QueryRow(ctx, `SELECT id FROM dictation WHERE member_id = $1 AND client_id = $2`, c.MemberID, req.ClientID).Scan(&id); err != nil {
			return Response{}, err
		}
		return s.Get(ctx, c, id)
	}
	if err != nil {
		return Response{}, err
	}

	transcript := req.Transcript
	if len(req.Audio) > 0 {
		if s.Store != nil {
			sum := sha256.Sum256(req.Audio)
			key := fmt.Sprintf("dictation/%d/%d-%s%s", c.HouseholdID, id, hex.EncodeToString(sum[:6]), audioExt(req.AudioMIME))
			if err := s.Store.Put(ctx, key, req.Audio); err != nil {
				return Response{}, err
			}
			if _, err := s.Sys.Exec(ctx, `UPDATE dictation SET audio_ref = $2 WHERE id = $1`, id, key); err != nil {
				return Response{}, err
			}
		}
		if transcript == "" {
			if s.Models == nil {
				return s.finish(ctx, c, id, "", Intent{Intent: Unknown}, "", "failed", OutFailed,
					map[string]any{"reason": "audio can't be transcribed here; send the phone's transcript"})
			}
			t, err := s.Models.Transcribe(ctx, c.HouseholdID, id, req.Audio, req.AudioMIME)
			if err != nil {
				s.warn("dictation: transcription failed", id, err)
				return s.finish(ctx, c, id, "", Intent{Intent: Unknown}, "", "failed", OutFailed,
					map[string]any{"reason": "couldn't transcribe the audio"})
			}
			transcript = t
		}
	}
	transcript = ingest.Redact(transcript)
	at := s.now()
	if req.RecordedAt != nil && !req.RecordedAt.IsZero() && req.RecordedAt.Before(at.Add(5*time.Minute)) {
		at = *req.RecordedAt
	}
	in := Parse(transcript, at)
	by := "parser"
	if in.Confidence < Sure && s.Models != nil {
		m, err := s.Models.Intent(ctx, c.HouseholdID, id, transcript, at)
		if err != nil {
			s.warn("dictation: no model reading", id, err)
		} else if m != nil && m.Intent != Unknown {
			in, by = *m, "model"
		}
	}
	var res Response
	err = db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		res, err = s.decide(ctx, tx, c, id, transcript, in, by, false, at)
		return
	})
	return res, err
}

func (s *Service) warn(msg string, id int64, err error) {
	if s.Log != nil {
		s.Log.Warn(msg, "dictation", id, "err", err)
	}
}

func audioExt(mime string) string {
	switch {
	case strings.Contains(mime, "ogg"):
		return ".ogg"
	case strings.Contains(mime, "webm"):
		return ".webm"
	case strings.Contains(mime, "mp4"), strings.Contains(mime, "m4a"), strings.Contains(mime, "aac"):
		return ".m4a"
	case strings.Contains(mime, "wav"):
		return ".wav"
	case strings.Contains(mime, "amr"):
		return ".amr"
	}
	return ".audio"
}

// finish stores the outcome on its own (no other writes).
func (s *Service) finish(ctx context.Context, c capture.Caller, id int64, transcript string, in Intent, by, status, outcome string, result map[string]any) (Response, error) {
	var res Response
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) (err error) {
		res, err = save(ctx, tx, id, transcript, in, by, status, outcome, result)
		return
	})
	return res, err
}

func save(ctx context.Context, q db.Q, id int64, transcript string, in Intent, by, status, outcome string, result map[string]any) (Response, error) {
	if result == nil {
		result = map[string]any{}
	}
	parsed, _ := json.Marshal(in)
	rb, _ := json.Marshal(result)
	var byArg *string
	if by != "" {
		byArg = &by
	}
	intent := in.Intent
	if intent == "" {
		intent = Unknown
	}
	_, err := q.Exec(ctx, `UPDATE dictation SET transcript = COALESCE(NULLIF($2, ''), transcript), intent = $3, parsed = $4,
		confidence = $5, parsed_by = $6, status = $7, outcome = $8, result = $9,
		decided_at = CASE WHEN $7 IN ('done','rejected') THEN now() ELSE decided_at END WHERE id = $1`,
		id, transcript, intent, parsed, clamp(in.Confidence), byArg, status, outcome, rb)
	if err != nil {
		return Response{}, err
	}
	return Response{ID: id, Status: status, Transcript: transcript, Intent: in, ParsedBy: by, Outcome: outcome, Result: result}, nil
}

func clamp(f float64) float64 {
	if f < 0 {
		return 0
	}
	if f > 1 {
		return 1
	}
	return float64(int(f*1000)) / 1000
}

// Get reads the member's own dictation.
func (s *Service) Get(ctx context.Context, c capture.Caller, id int64) (Response, error) {
	return get(ctx, s.Sys, c, id)
}

func get(ctx context.Context, q db.Q, c capture.Caller, id int64) (Response, error) {
	var r Response
	var transcript, outcome, by *string
	var parsed, result []byte
	err := q.QueryRow(ctx, `SELECT id, status, transcript, parsed, parsed_by, outcome, result FROM dictation
		WHERE id = $1 AND household_id = $2 AND member_id = $3`, id, c.HouseholdID, c.MemberID).
		Scan(&r.ID, &r.Status, &transcript, &parsed, &by, &outcome, &result)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	if transcript != nil {
		r.Transcript = *transcript
	}
	if outcome != nil {
		r.Outcome = *outcome
	}
	if by != nil {
		r.ParsedBy = *by
	}
	if len(parsed) > 0 {
		json.Unmarshal(parsed, &r.Intent)
	}
	json.Unmarshal(result, &r.Result)
	if r.Result == nil {
		r.Result = map[string]any{}
	}
	return r, nil
}

// Confirm answers a dictation the backend asked about. With reject it is dropped. Otherwise the
// stored reading, or the phone's edited one in its place, is acted on as the member's own word.
func (s *Service) Confirm(ctx context.Context, c capture.Caller, id int64, edits *Intent, reject bool) (Response, error) {
	var res Response
	var label *Intent
	var edited bool
	var transcript string
	err := db.InTx(ctx, s.Sys, func(tx pgx.Tx) error {
		cur, err := get(ctx, tx, c, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM dictation WHERE id = $1 FOR UPDATE`, id); err != nil {
			return err
		}
		if cur.Status != "needs_confirm" && cur.Status != "not_understood" {
			return ErrDecided
		}
		transcript = cur.Transcript
		if reject {
			res, err = save(ctx, tx, id, "", cur.Intent, cur.ParsedBy, "rejected", OutRejected, map[string]any{})
			return err
		}
		in, by := cur.Intent, cur.ParsedBy
		if edits != nil {
			e := *edits
			e.Confidence, e.Unsure = 1, nil
			cmp := cur.Intent
			cmp.Confidence, cmp.Unsure = 1, nil
			if !reflect.DeepEqual(e, cmp) {
				in, by, edited = e, "member", true
			}
		}
		if in.Intent == "" || in.Intent == Unknown {
			return fmt.Errorf("%w: say what this is (intent)", ErrInvalid)
		}
		if cur.ParsedBy == "model" {
			l := in
			label = &l
		}
		in.Confidence = 1
		res, err = s.decide(ctx, tx, c, id, "", in, by, true, s.now())
		return err
	})
	if err == nil && label != nil && s.Models != nil && res.Status == "done" {
		if lerr := s.Models.Label(ctx, c.HouseholdID, id, transcript, *label, edited, c.MemberID); lerr != nil {
			s.warn("dictation: label not recorded", id, lerr)
		}
	}
	return res, err
}

// decide acts on a reading, or keeps it for the phone to confirm. confirmed: the member confirmed it.
func (s *Service) decide(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, confirmed bool, at time.Time) (Response, error) {
	if in.Intent == Unknown || in.Intent == "" {
		return save(ctx, tx, id, transcript, in, by, "not_understood", OutNotUnderstood,
			map[string]any{"message": "Not understood. Try \"paid 200 cash for auto\" or \"how much this month?\""})
	}
	// Questions only read: answer them whoever read the words.
	if in.Intent == Question {
		ans, err := s.answer(ctx, c, in, at)
		if err != nil {
			return Response{}, err
		}
		return save(ctx, tx, id, transcript, in, by, "done", OutAnswer, ans)
	}
	ask := func(why string, extra map[string]any) (Response, error) {
		r := map[string]any{"message": why}
		for k, v := range extra {
			r[k] = v
		}
		return save(ctx, tx, id, transcript, in, by, "needs_confirm", OutNeedsConfirm, r)
	}
	// A model's reading, or an unsure one, never acts without the member.
	if !confirmed && (by == "model" || in.Confidence < Sure) {
		why := "Please check this before it is saved."
		if len(in.Unsure) > 0 {
			why = "Please check: " + strings.Join(in.Unsure, ", ")
		}
		return ask(why, nil)
	}
	switch in.Intent {
	case Expense, Split:
		return s.expense(ctx, tx, c, id, transcript, in, by, at, ask)
	case Float:
		return s.float(ctx, tx, c, id, transcript, in, by, at, ask)
	case Staff:
		return s.staffEvent(ctx, tx, c, id, transcript, in, by, at, ask)
	case Loan:
		return s.loan(ctx, tx, c, id, transcript, in, by, at, ask)
	case Gift:
		return s.gift(ctx, tx, c, id, transcript, in, by, at, ask)
	case Reminder:
		return s.reminder(ctx, tx, c, id, transcript, in, by, at, ask)
	case Context:
		return s.context(ctx, tx, c, id, transcript, in, by, at, ask)
	}
	return ask("Unknown intent "+in.Intent, nil)
}

type askFn func(why string, extra map[string]any) (Response, error)

// ---------------------------------------------------------------------------
// Members and accounts

type member struct {
	ID   int64  `json:"id"`
	Name string `json:"display_name"`
}

func members(ctx context.Context, q db.Q, hh int64) ([]member, error) {
	rows, err := q.Query(ctx, `SELECT id, display_name FROM member WHERE household_id = $1 ORDER BY id`, hh)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[member])
}

var relations = map[string][]string{
	"mom":  {"mom", "mum", "mummy", "mumma", "mother", "maa", "ma", "mommy", "amma", "ammi", "aai"},
	"dad":  {"dad", "papa", "father", "daddy", "pappa", "pitaji", "abba", "baba"},
	"bro":  {"brother", "bhai", "bhaiya", "bro"},
	"sis":  {"sister", "didi", "behen", "sis"},
	"gran": {"grandma", "dadi", "nani", "grandpa", "dada", "nana"},
}

// resolvePerson finds the household member a spoken name or relation means; nil when none or
// several match.
func resolvePerson(word string, ms []member) *int64 {
	w := strings.ToLower(strings.TrimSpace(word))
	if w == "" {
		return nil
	}
	alts := []string{w}
	for _, list := range relations {
		for _, x := range list {
			if x == w {
				alts = list
			}
		}
	}
	var hit *int64
	n := 0
	for i := range ms {
		name := strings.ToLower(ms[i].Name)
		first := strings.Fields(name)
		for _, a := range alts {
			if name == a || (len(first) > 0 && first[0] == a) {
				if hit == nil || *hit != ms[i].ID {
					n++
				}
				hit = &ms[i].ID
				break
			}
		}
	}
	if n != 1 {
		return nil
	}
	return hit
}

type account struct {
	ID          int64  `json:"account_id"`
	Kind        string `json:"kind"`
	Institution string `json:"institution"`
	Last4       string `json:"last4,omitempty"`
	Name        string `json:"ledger_account"`
}

// usableAccounts are the registry accounts the member owns, manages or uses (not floats: those are
// chosen by the float itself).
func usableAccounts(ctx context.Context, q db.Q, hh, m int64) ([]account, error) {
	rows, err := q.Query(ctx, `SELECT r.id, r.kind, r.institution, COALESCE(r.last4, ''), a.name
		FROM account_registry r JOIN account a ON a.id = r.account_id
		WHERE r.household_id = $1 AND r.kind <> 'demat' AND a.name NOT LIKE 'Assets:Cash:Float:%'
		  AND NOT EXISTS (SELECT 1 FROM broker_funds bf WHERE bf.registry_id = r.id)
		  AND (r.legal_owner_member_id = $2 OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = r.id
		       AND x.member_id = $2 AND x.role IN ('manager','user')))
		ORDER BY r.id`, hh, m)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[account])
}

var digits4 = regexp.MustCompile(`\b(\d{4})\b`)

var kindWords = map[string]string{"card": "card", "credit": "card", "debit": "bank", "account": "bank", "a/c": "bank",
	"bank": "bank", "savings": "bank", "upi": "upi", "gpay": "upi", "phonepe": "upi", "paytm": "wallet", "wallet": "wallet"}

// resolveAccount picks the account a hint names: last four digits, else institution and kind words.
func resolveAccount(hint string, list []account) (*account, []account) {
	hint = strings.ToLower(hint)
	var hits []account
	if m := digits4.FindStringSubmatch(hint); m != nil {
		for _, a := range list {
			if a.Last4 == m[1] {
				hits = append(hits, a)
			}
		}
	} else {
		kind := ""
		var words []string
		for _, w := range strings.Fields(hint) {
			if k, ok := kindWords[w]; ok {
				if kind == "" || k == "card" {
					kind = k
				}
				continue
			}
			if w != "my" && w != "the" && w != "ending" && w != "in" && w != "google" && w != "pay" {
				words = append(words, w)
			}
		}
		for _, a := range list {
			if kind != "" && a.Kind != kind && !(kind == "upi" && a.Kind == "bank") {
				continue
			}
			inst := strings.ToLower(a.Institution)
			ok := true
			for _, w := range words {
				if !strings.Contains(inst, w) {
					ok = false
				}
			}
			if ok && (len(words) > 0 || kind != "") {
				hits = append(hits, a)
			}
		}
	}
	if len(hits) == 1 {
		return &hits[0], nil
	}
	if len(hits) == 0 {
		return nil, list
	}
	return nil, hits
}

// ---------------------------------------------------------------------------
// Expenses and splits

func (s *Service) expense(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	if in.AmountPaise <= 0 {
		return ask("How much?", nil)
	}
	if !in.staffDone && in.Counterparty != "" {
		if st, err := staff.Find(ctx, tx, c.HouseholdID, in.Counterparty); err != nil {
			return Response{}, err
		} else if st != nil && strings.Contains(strings.ToLower(st.Name), strings.ToLower(strings.Fields(in.Counterparty)[0])) {
			// "paid Sunita 8000": a name (not just a role word) of someone who works for the household.
			in.Intent, in.Person = Staff, in.Counterparty
			return s.staffEvent(ctx, tx, c, id, transcript, in, by, at, ask)
		}
	}
	result := map[string]any{}
	var reg *int64
	var fromFloat *int64
	switch {
	case in.AccountID != nil:
		list, err := usableAccounts(ctx, tx, c.HouseholdID, c.MemberID)
		if err != nil {
			return Response{}, err
		}
		for _, a := range list {
			if a.ID == *in.AccountID {
				reg = &a.ID
			}
		}
		if reg == nil {
			if f, err := floats.OpenFor(ctx, tx, c.HouseholdID, c.MemberID); err != nil {
				return Response{}, err
			} else if f != nil && f.RegistryID == *in.AccountID {
				reg, fromFloat = &f.RegistryID, &f.ID
			}
		}
		if reg == nil {
			return ask("That account isn't one of yours.", map[string]any{"accounts": list})
		}
	case in.PaidWith == "account":
		list, err := usableAccounts(ctx, tx, c.HouseholdID, c.MemberID)
		if err != nil {
			return Response{}, err
		}
		a, cands := resolveAccount(in.AccountHint, list)
		if a == nil {
			return ask("Which account paid?", map[string]any{"accounts": cands})
		}
		reg = &a.ID
	case in.PaidWith == "":
		// Not said: the same payment may already have come in by SMS or notification.
		pid, err := findCapture(ctx, tx, c, in.AmountPaise, at)
		if err != nil {
			return Response{}, err
		}
		if pid != nil {
			if err := enrich(ctx, tx, *pid, in); err != nil {
				return Response{}, err
			}
			result["proposal_id"] = *pid
			result["message"] = "Already captured from your bank alert; added what you said to it."
			if in.Intent == Split {
				result["split_with"] = in.SplitWith
				result["splitwise"] = "not posted: add it to Splitwise yourself for now"
			}
			if _, err := tx.Exec(ctx, `UPDATE dictation SET proposal_id = $2 WHERE id = $1`, id, *pid); err != nil {
				return Response{}, err
			}
			return save(ctx, tx, id, transcript, in, by, "done", OutLinkedCapture, result)
		}
	}
	if reg == nil {
		// Cash: the member's open float first, else their own wallet.
		f, err := floats.OpenFor(ctx, tx, c.HouseholdID, c.MemberID)
		if err != nil {
			return Response{}, err
		}
		if f != nil {
			reg, fromFloat = &f.RegistryID, &f.ID
		} else {
			w, err := floats.Wallet(ctx, tx, c.HouseholdID, c.MemberID)
			if err != nil {
				return Response{}, err
			}
			reg = &w
		}
	}
	evID, err := rawEvent(ctx, tx, c, id, transcript, at)
	if err != nil {
		return Response{}, err
	}
	cp := in.Counterparty
	if cp == "" {
		cp = in.What
	}
	src := capture.Source{RawEventID: evID, Sender: "dictation", ReceivedAt: at, DeviceID: devicePtr(c),
		DocKind: "dictation", Channel: "dictation", RegistryID: reg, SpentFor: in.SpentFor}
	pr, err := capture.Propose(ctx, tx, c, src, capture.Parsed{AmountPaise: in.AmountPaise, Direction: "debit",
		Counterparty: cp, OccurredAt: &at}, 1, at)
	if err != nil {
		return Response{}, err
	}
	if pr.ProposalID == nil {
		return ask("Couldn't record this: "+pr.Message, nil)
	}
	if pr.Status == "new" {
		if err := enrich(ctx, tx, *pr.ProposalID, in); err != nil {
			return Response{}, err
		}
	}
	result["proposal_id"] = *pr.ProposalID
	result["proposal_status"] = pr.Status
	result["account_id"] = *reg
	if pr.NudgeID != nil {
		result["nudge_id"] = *pr.NudgeID
	}
	if pr.AutoPosted {
		result["auto_posted"] = true
	}
	var sugg *string
	tx.QueryRow(ctx, `SELECT a.name FROM txn_proposal p JOIN account a ON a.id = p.suggested_account_id WHERE p.id = $1`, *pr.ProposalID).Scan(&sugg)
	if sugg != nil {
		result["suggested"] = *sugg
	}
	if fromFloat != nil {
		result["float_id"] = *fromFloat
	}
	if in.Intent == Split {
		// Posting to Splitwise needs the member's confirmation and is not built yet: the proposal
		// carries spent_for = shared, and the split is kept on the dictation.
		result["split_with"] = in.SplitWith
		result["splitwise"] = "not posted: add it to Splitwise yourself for now"
	}
	if _, err := tx.Exec(ctx, `UPDATE dictation SET proposal_id = $2, raw_event_id = $3 WHERE id = $1`, id, *pr.ProposalID, evID); err != nil {
		return Response{}, err
	}
	return save(ctx, tx, id, transcript, in, by, "done", OutProposal, result)
}

func devicePtr(c capture.Caller) *int64 {
	if c.DeviceID == 0 {
		return nil
	}
	d := c.DeviceID
	return &d
}

func rawEvent(ctx context.Context, q db.Q, c capture.Caller, id int64, transcript string, at time.Time) (int64, error) {
	if transcript == "" {
		if err := q.QueryRow(ctx, `SELECT COALESCE(transcript, '') FROM dictation WHERE id = $1`, id).Scan(&transcript); err != nil {
			return 0, err
		}
	}
	if transcript == "" {
		transcript = "(dictation)"
	}
	sum := sha256.Sum256([]byte(transcript))
	var ev int64
	err := q.QueryRow(ctx, `INSERT INTO raw_event (household_id, member_id, source, source_ref, received_at, sender, body_redacted, content_sha256)
		VALUES ($1, $2, 'dictation', $3, $4, 'dictation', $5, $6)
		ON CONFLICT (household_id, source, source_ref) DO NOTHING RETURNING id`,
		c.HouseholdID, c.MemberID, fmt.Sprintf("dictation:%d", id), at, transcript, hex.EncodeToString(sum[:])).Scan(&ev)
	if errors.Is(err, pgx.ErrNoRows) {
		// Confirmed again after a failed attempt: the event is already there.
		err = q.QueryRow(ctx, `SELECT id FROM raw_event WHERE household_id = $1 AND source = 'dictation' AND source_ref = $2`,
			c.HouseholdID, fmt.Sprintf("dictation:%d", id)).Scan(&ev)
	}
	return ev, err
}

// findCapture finds a payment the member's phones already captured (not by dictation): same amount,
// a debit on an account they use, within a day of the dictation.
func findCapture(ctx context.Context, q db.Q, c capture.Caller, amount int64, at time.Time) (*int64, error) {
	rows, err := q.Query(ctx, `SELECT p.id FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id
		JOIN account_registry g ON g.id = p.registry_id
		WHERE p.household_id = $1 AND p.amount_paise = $2 AND p.direction = 'debit' AND r.source <> 'dictation'
		  AND p.status <> 'rejected' AND p.occurred_at BETWEEN $3 AND $4
		  AND (g.legal_owner_member_id = $5 OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = g.id
		       AND x.member_id = $5 AND x.role IN ('manager','user')))
		  AND NOT EXISTS (SELECT 1 FROM dictation d WHERE d.proposal_id = p.id)
		ORDER BY abs(extract(epoch FROM p.occurred_at - $6)) LIMIT 2`,
		c.HouseholdID, amount, at.Add(-24*time.Hour), at.Add(2*time.Hour), c.MemberID, at)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) != 1 {
		return nil, err // none, or two look-alikes: don't guess
	}
	return &ids[0], nil
}

// findCredit: like findCapture, a credit of the amount that came in up to a day before.
func findCredit(ctx context.Context, q db.Q, c capture.Caller, amount int64, at time.Time) (*int64, error) {
	rows, err := q.Query(ctx, `SELECT p.id FROM txn_proposal p JOIN raw_event r ON r.id = p.raw_event_id
		JOIN account_registry g ON g.id = p.registry_id
		WHERE p.household_id = $1 AND p.amount_paise = $2 AND p.direction = 'credit' AND r.source <> 'dictation'
		  AND p.status = 'pending' AND p.occurred_at BETWEEN $3 AND $4
		  AND (g.legal_owner_member_id = $5 OR EXISTS (SELECT 1 FROM account_access x WHERE x.registry_id = g.id
		       AND x.member_id = $5 AND x.role IN ('manager','user')))
		  AND NOT EXISTS (SELECT 1 FROM dictation d WHERE d.proposal_id = p.id)
		ORDER BY abs(extract(epoch FROM p.occurred_at - $6)) LIMIT 2`,
		c.HouseholdID, amount, at.Add(-24*time.Hour), at.Add(2*time.Hour), c.MemberID, at)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(ids) != 1 {
		return nil, err
	}
	return &ids[0], nil
}

// enrich puts what the member said on a proposal: its category suggestion (when merchant memory
// has none), a note, and who it was for while the proposal is pending.
func enrich(ctx context.Context, q db.Q, pid int64, in Intent) error {
	if in.Category != "" && strings.HasPrefix(in.Category, "Expenses:") {
		var hh int64
		if err := q.QueryRow(ctx, `SELECT household_id FROM txn_proposal WHERE id = $1`, pid).Scan(&hh); err != nil {
			return err
		}
		cat, err := ledger.EnsureAccount(ctx, q, hh, in.Category, "expense", nil)
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = $2 WHERE id = $1 AND suggested_account_id IS NULL`, pid, cat); err != nil {
			return err
		}
	}
	note := in.What
	if in.Intent == Split && len(in.SplitWith) > 0 {
		note = strings.TrimSpace(note + " (split with " + strings.Join(in.SplitWith, ", ") + ")")
	}
	if note != "" {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET note = COALESCE(note, $2) WHERE id = $1`, pid, note); err != nil {
			return err
		}
	}
	if in.SpentFor == "family" || in.SpentFor == "shared" {
		if _, err := q.Exec(ctx, `UPDATE txn_proposal SET spent_for = $2, spent_for_member_id = NULL,
			attribution = attribution || '{"spent_for":"asked"}'::jsonb
			WHERE id = $1 AND status = 'pending' AND spent_by_member_id IS NOT NULL`, pid, in.SpentFor); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Floats

func (s *Service) float(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	if in.AmountPaise <= 0 {
		return ask("How much cash?", nil)
	}
	ms, err := members(ctx, tx, c.HouseholdID)
	if err != nil {
		return Response{}, err
	}
	holder := in.PersonMemberID
	if holder == nil {
		holder = resolvePerson(in.Person, ms)
	} else if !memberIn(*holder, ms) {
		return ask("Who got the cash?", map[string]any{"members": ms})
	}
	if holder == nil {
		// Not a household member (a driver, a shopkeeper): a cash payment to them.
		if in.Person == "" {
			return ask("Who got the cash?", map[string]any{"members": ms})
		}
		if st, err := staff.Find(ctx, tx, c.HouseholdID, in.Person); err != nil {
			return Response{}, err
		} else if st != nil {
			in.Intent = Staff
			return s.staffEvent(ctx, tx, c, id, transcript, in, by, at, ask)
		}
		in2 := in
		in2.Intent, in2.Counterparty, in2.PaidWith = Expense, in.Person, "cash"
		if in2.Category == "" {
			in2.Category = CategoryFor(in.Person + " " + in.What)
		}
		return s.expense(ctx, tx, c, id, transcript, in2, by, at, ask)
	}
	if *holder == c.MemberID {
		return ask("Who got the cash? (not yourself)", map[string]any{"members": ms})
	}
	in.PersonMemberID = holder
	f, created, err := floats.Give(ctx, tx, floats.Funding{HouseholdID: c.HouseholdID, Giver: c.MemberID, Holder: *holder,
		AmountPaise: in.AmountPaise, SourceRegistryID: in.AccountID, On: at, DictationID: &id})
	if errors.Is(err, floats.ErrInvalid) {
		return ask(err.Error(), nil)
	}
	if err != nil {
		return Response{}, err
	}
	msg := "Cash float opened."
	if !created {
		msg = "Added to the open cash float."
	}
	return save(ctx, tx, id, transcript, in, by, "done", OutFloat, map[string]any{"float_id": f.ID, "float": f, "new_float": created, "message": msg})
}

// staffEvent: pay or leave for someone who works for the household. Leave is noted; pay is an
// ordinary dictated spend (cash from the member's float or wallet, a named account, or a payment
// already captured), booked to staff pay and recorded against the person.
func (s *Service) staffEvent(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	st, err := staff.Find(ctx, tx, c.HouseholdID, in.Person)
	if err != nil {
		return Response{}, err
	}
	if st == nil {
		who := in.Person
		if who == "" {
			who = "they"
		}
		return ask("Who is "+who+"? Add them under Staff first (name and role), then say it again.", nil)
	}
	if in.StaffKind == "leave" {
		evs, err := staff.Add(ctx, tx, staff.Record{HouseholdID: c.HouseholdID, StaffID: st.ID, By: c.MemberID, Kind: "leave",
			Days: in.Days, Source: "dictation", DictationID: &id, Note: transcript, On: at})
		if errors.Is(err, staff.ErrInvalid) {
			return ask(err.Error(), nil)
		}
		if err != nil {
			return Response{}, err
		}
		return save(ctx, tx, id, transcript, in, by, "done", OutStaff, map[string]any{"staff_id": st.ID, "events": evs,
			"message": fmt.Sprintf("Noted %g day(s) of leave for %s.", in.Days, st.Name)})
	}
	in2 := in
	in2.Intent, in2.Counterparty, in2.Category, in2.SpentFor, in2.staffDone = Expense, st.Name, staff.Category, "family", true
	if in2.PaidWith == "" && st.PayMode == "cash" {
		in2.PaidWith = "cash"
	}
	res, err := s.expense(ctx, tx, c, id, transcript, in2, by, at, ask)
	if err != nil || res.Status != "done" {
		return res, err
	}
	pid, _ := res.Result["proposal_id"].(int64)
	if pid == 0 {
		return res, nil
	}
	evs, err := staff.Add(ctx, tx, staff.Record{HouseholdID: c.HouseholdID, StaffID: st.ID, By: c.MemberID, Kind: in.StaffKind,
		AmountPaise: in.AmountPaise, ProposalID: &pid, Source: "dictation", DictationID: &id, Note: transcript, On: at})
	if errors.Is(err, staff.ErrInvalid) {
		return ask(err.Error(), nil)
	}
	if err != nil {
		return Response{}, err
	}
	res.Result["staff_id"] = st.ID
	res.Result["events"] = evs
	kind := evs[0].Kind
	if kind == "unsorted" {
		res.Result["message"] = fmt.Sprintf("Recorded %s to %s. Salary, advance or bonus? There's a card to say.", splitwise.Rupees(in.AmountPaise), st.Name)
	} else {
		res.Result["message"] = fmt.Sprintf("Recorded %s %s to %s.", splitwise.Rupees(in.AmountPaise), kind, st.Name)
	}
	in.PersonMemberID = nil
	return save(ctx, tx, id, transcript, in, by, "done", OutStaff, res.Result)
}

func memberIn(id int64, ms []member) bool {
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Reminders

func (s *Service) reminder(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	due, err := time.Parse("2006-01-02", in.DueOn)
	if err != nil {
		return ask("By when?", nil)
	}
	m := c.MemberID
	if in.ReminderKind == "refund" {
		if in.Counterparty == "" {
			return ask("A refund from whom?", nil)
		}
		o := oblig.Obligation{HouseholdID: c.HouseholdID, MemberID: &m, Kind: oblig.Refund,
			Title: "Refund from " + in.Counterparty, DueBy: &due, Counterparty: in.Counterparty, OpenedBy: "user",
			Matcher:   map[string]any{"direction": "credit", "counterparty": in.Counterparty},
			DedupeKey: fmt.Sprintf("dictation:%d", id)}
		if in.AmountPaise > 0 {
			amt := in.AmountPaise
			o.ExpectedPaise = &amt
			o.Matcher["amount_paise"] = amt
		}
		oid, _, err := oblig.Open(ctx, tx, o)
		if errors.Is(err, oblig.ErrInvalid) {
			return ask(err.Error(), nil)
		}
		if err != nil {
			return Response{}, err
		}
		if _, err := tx.Exec(ctx, `UPDATE dictation SET obligation_id = $2 WHERE id = $1`, id, oid); err != nil {
			return Response{}, err
		}
		return save(ctx, tx, id, transcript, in, by, "done", OutObligation, map[string]any{"obligation_id": oid,
			"message": fmt.Sprintf("Watching for the refund from %s by %s.", in.Counterparty, due.Format("Mon 2 Jan"))})
	}
	text := in.Text
	if text == "" {
		text = transcript
	}
	if text == "" {
		return ask("Remind you about what?", nil)
	}
	title := fmt.Sprintf("Reminder (%s): %s", due.Format("Mon 2 Jan"), text)
	if in.AmountPaise > 0 {
		title += " — " + splitwise.Rupees(in.AmountPaise)
	}
	key := fmt.Sprintf("dictation:%d", id)
	if _, err := inbox.Open(ctx, tx, inbox.Item{HouseholdID: c.HouseholdID, MemberID: &m, Kind: "dictation_reminder",
		DedupeKey: key, Title: title, Payload: map[string]any{"dictation_id": id, "due_on": in.DueOn, "text": text,
			"amount_paise": in.AmountPaise}}); err != nil {
		return Response{}, err
	}
	var itemID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM inbox_item WHERE household_id = $1 AND dedupe_key = $2`, c.HouseholdID, key).Scan(&itemID); err != nil {
		return Response{}, err
	}
	return save(ctx, tx, id, transcript, in, by, "done", OutReminder, map[string]any{"inbox_item_id": itemID, "message": title})
}

// ---------------------------------------------------------------------------
// Contexts: a proposed context (contexts become active only once confirmed on the Contexts screen).

func (s *Service) context(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	name, kind := strings.TrimSpace(in.Name), in.ContextKind
	if name == "" {
		name = in.Place
	}
	if name == "" {
		return ask("Where, or what is it for?", nil)
	}
	if kind == "" {
		kind = "trip"
		if in.Place == "" {
			kind = "other"
		}
	}
	var places []string
	if in.Place != "" {
		places = []string{in.Place}
	}
	var budget *int64
	if in.BudgetPaise > 0 {
		b := in.BudgetPaise
		budget = &b
	}
	var starts, ends *time.Time
	if t, err := time.Parse("2006-01-02", in.StartsOn); err == nil {
		starts = &t
	}
	if t, err := time.Parse("2006-01-02", in.EndsOn); err == nil {
		ends = &t
	}
	if starts != nil && ends != nil && ends.Before(*starts) {
		ends = nil
	}
	// contexts.Create proposes it (and asks in the inbox); the key makes a resend propose nothing new.
	me := c.MemberID
	key := fmt.Sprintf("dictation:%d", id)
	cid, _, err := contexts.Create(ctx, tx, c.HouseholdID, contexts.New{Kind: kind, Name: name, StartsOn: starts, EndsOn: ends,
		BudgetPaise: budget, ProposedFrom: "dictation", MemberIDs: []int64{me}, Places: places, ProposalKey: key, CreatedBy: &me})
	if err != nil {
		return Response{}, err
	}
	if cid == 0 {
		if err := tx.QueryRow(ctx, `SELECT id FROM context WHERE household_id = $1 AND proposal_key = $2`, c.HouseholdID, key).Scan(&cid); err != nil {
			return Response{}, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE dictation SET context_id = $2 WHERE id = $1`, id, cid); err != nil {
		return Response{}, err
	}
	msg := "Proposed a context: " + name
	if kind == "trip" {
		msg = "Proposed a trip context: " + name
	}
	if budget != nil {
		msg += " (budget " + splitwise.Rupees(*budget) + ")"
	}
	return save(ctx, tx, id, transcript, in, by, "done", OutContext, map[string]any{"context_id": cid,
		"message": msg + ". Confirm it on the Contexts screen."})
}

// ---------------------------------------------------------------------------
// Loans and gifts with people (backend/people)

func personTitle(p string) string {
	words := strings.Fields(p)
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// loan: the member's own words record it. A UPI or bank payment already captured is filed from its
// card (the words pick the loan for it); cash moves from or into their wallet; "owes me" opens it
// against opening balances.
func (s *Service) loan(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	if in.AmountPaise <= 0 {
		return ask("How much?", nil)
	}
	if in.Person == "" {
		return ask("With whom?", nil)
	}
	person := personTitle(in.Person)
	ms, err := members(ctx, tx, c.HouseholdID)
	if err != nil {
		return Response{}, err
	}
	if resolvePerson(in.Person, ms) != nil {
		return ask(person+" is in the household: money between members is a transfer or a cash float, not a loan.", nil)
	}
	result := map[string]any{"person": person, "kind": in.LoanKind}
	if in.PaidWith == "" && !in.LoanEarlier && (in.LoanKind == people.Lent || in.LoanKind == people.RepaidByMe) {
		// The payment may already have come in by SMS or notification: put the loan on it.
		pid, err := findCapture(ctx, tx, c, in.AmountPaise, at)
		if err != nil {
			return Response{}, err
		}
		if pid != nil {
			dir := people.DirLent
			if in.LoanKind == people.RepaidByMe {
				dir = people.DirBorrowed
			}
			acc, _, err := people.EnsureLoanAccount(ctx, tx, c.HouseholdID, c.MemberID, person, dir)
			if err != nil {
				return ask("Couldn't record this: "+err.Error(), nil)
			}
			if _, err := tx.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = $2 WHERE id = $1 AND status = 'pending'`, *pid, acc); err != nil {
				return Response{}, err
			}
			if _, err := tx.Exec(ctx, `UPDATE dictation SET proposal_id = $2 WHERE id = $1`, id, *pid); err != nil {
				return Response{}, err
			}
			result["proposal_id"] = *pid
			result["message"] = "Already captured from your bank alert: its card now suggests the loan."
			return save(ctx, tx, id, transcript, in, by, "done", OutLinkedCapture, result)
		}
	}
	how := "cash"
	if in.LoanEarlier {
		how = "earlier"
	}
	e, err := people.RecordLoan(ctx, tx, c.HouseholdID, c.MemberID, people.LoanInput{Person: person, Kind: in.LoanKind,
		AmountPaise: in.AmountPaise, How: how}, "member", at)
	if err != nil {
		if errors.Is(err, people.ErrInvalid) {
			return ask(strings.TrimPrefix(err.Error(), "invalid: "), nil)
		}
		return Response{}, err
	}
	result["event_id"] = e.ID
	result["entry_id"] = e.EntryID
	result["message"] = "Recorded"
	return save(ctx, tx, id, transcript, in, by, "done", OutPeople, result)
}

// gift: a gift given goes through the usual card (filed as a gift; from the wallet when said in
// cash). One received in cash (said, or an envelope or shagun) is booked into the member's wallet; one
// whose credit has already come in is suggested on that payment's card; any other is noted, and the
// credit takes the note over when it is filed as a gift.
func (s *Service) gift(ctx context.Context, tx pgx.Tx, c capture.Caller, id int64, transcript string, in Intent, by string, at time.Time, ask askFn) (Response, error) {
	if in.Person == "" {
		return ask("Who was the gift for, or from?", nil)
	}
	person := personTitle(in.Person)
	if in.GiftDir == "given" {
		in.Intent, in.Category, in.Counterparty = Expense, people.GiftsExpense, person
		if in.What == "" && in.Occasion != "" {
			in.What = in.Occasion + " gift"
		}
		return s.expense(ctx, tx, c, id, transcript, in, by, at, ask)
	}
	result := map[string]any{"person": person}
	how := people.GiftBank
	msg := "Noted: " + person + " gave " + splitwise.Rupees(in.AmountPaise) + ". When the money shows up in your bank, I'll file it as this gift."
	if in.PaidWith == "cash" {
		how = people.GiftCash
		msg = "Recorded: " + person + " gave " + splitwise.Rupees(in.AmountPaise) + " in cash, into your wallet"
	} else {
		pid, err := findCredit(ctx, tx, c, in.AmountPaise, at)
		if err != nil {
			return Response{}, err
		}
		if pid != nil {
			gifts, err := ledger.EnsureAccount(ctx, tx, c.HouseholdID, people.GiftsIncome, "income", nil)
			if err != nil {
				return Response{}, err
			}
			if _, err := tx.Exec(ctx, `UPDATE txn_proposal SET suggested_account_id = $2 WHERE id = $1 AND status = 'pending'`, *pid, gifts); err != nil {
				return Response{}, err
			}
			if _, err := tx.Exec(ctx, `UPDATE dictation SET proposal_id = $2 WHERE id = $1`, id, *pid); err != nil {
				return Response{}, err
			}
			result["proposal_id"] = *pid
			result["message"] = "Already came in from your bank alert: its card now suggests a gift from " + person + "."
			return save(ctx, tx, id, transcript, in, by, "done", OutLinkedCapture, result)
		}
	}
	e, err := people.AddGift(ctx, tx, c.HouseholdID, c.MemberID, people.GiftInput{Person: person, Direction: "received",
		AmountPaise: in.AmountPaise, Occasion: in.Occasion, On: at.In(IST).Format("2006-01-02"), How: how}, "member", at)
	if err != nil {
		if errors.Is(err, people.ErrInvalid) {
			return ask(strings.TrimPrefix(err.Error(), "invalid: "), nil)
		}
		return Response{}, err
	}
	result["event_id"], result["entry_id"], result["message"] = e.ID, e.EntryID, msg
	return save(ctx, tx, id, transcript, in, by, "done", OutPeople, result)
}
