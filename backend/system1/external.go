package system1

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kairavsheth/money-agent/backend/external"
	"github.com/kairavsheth/money-agent/backend/router"
)

// ExternalModel is the model name stored on decisions the backfill processor made.
const ExternalModel = "backfill-processor"

// S1Item is what the backfill processor sees of a payment to decide: the same state and questions
// a System One model gets.
type S1Item struct {
	ProposalID int64             `json:"proposal_id"`
	MemberID   int64             `json:"member_id"`
	State      json.RawMessage   `json:"state"`
	Questions  []router.Question `json:"questions"`
}

// S1Answer is the backfill processor's answer: question name -> option id -> probability (a
// yes/no question has "yes" alone), as a System One model answers.
type S1Answer struct {
	Decision map[string]map[string]float64 `json:"decision"`
}

// S1Instructions say how to answer, as the System One models are told by their API.
const S1Instructions = `Answer every question with a probability for each listed option id (a "noul" question: only "yes",
the probability that the statement is true; a "score" question: the level positions "0".."n-1"). Use the
state: the payee's filed history (counts and decayed weights), similar payees, the place, the time and the
running plans. Name only listed ids; never write a label or a number of your own. A top answer at 0.85 or
more shows as one chip, so be that sure only when the history makes it clear.`

func s1Subject(proposalID int64) string { return fmt.Sprintf("proposal:%d", proposalID) }

// externalDecision returns the backfill processor's decision for the payment, or sets the payment
// aside for it (external.ErrPending). An answer to other questions than the payment's current
// ones is asked again.
func (e *Engine) externalDecision(ctx context.Context, in PaymentIn, state []byte, qs []router.Question, now time.Time) (map[string]map[string]float64, error) {
	subject := s1Subject(in.ProposalID)
	hash := external.Hash(qs)
	it, err := external.BySubject(ctx, e.Sys, in.HouseholdID, external.KindS1, subject)
	if err != nil {
		return nil, err
	}
	if it != nil && it.InputHash == hash && it.Answer != nil && (it.State == external.StateAnswered || it.State == external.StateApplied) {
		var a S1Answer
		if err := json.Unmarshal(it.Answer, &a); err == nil {
			d, err := router.CleanDecision(qs, a.Decision)
			if err == nil {
				if it.State == external.StateAnswered {
					if err := external.SetState(ctx, e.Sys, it.ID, external.StateApplied, nil, "", now); err != nil {
						return nil, err
					}
				}
				return d, nil
			}
			// Asked again, with why.
			if err := external.SetState(ctx, e.Sys, it.ID, external.StatePending, nil, err.Error(), now); err != nil {
				return nil, err
			}
			return nil, external.ErrPending
		}
	}
	if err := external.Enqueue(ctx, e.Sys, in.HouseholdID, nil, external.KindS1, subject,
		S1Item{ProposalID: in.ProposalID, MemberID: in.MemberID, State: state, Questions: qs}, hash); err != nil {
		return nil, err
	}
	return nil, external.ErrPending
}

// CheckS1Answer checks an answer against the item's questions.
func CheckS1Answer(it external.Item, raw json.RawMessage) (json.RawMessage, error) {
	var in S1Item
	if err := json.Unmarshal(it.Input, &in); err != nil {
		return nil, err
	}
	var a S1Answer
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	d, err := router.CleanDecision(in.Questions, a.Decision)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", external.ErrInvalid, err)
	}
	b, _ := json.Marshal(S1Answer{Decision: d})
	return b, nil
}
