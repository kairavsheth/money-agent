package router

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kairavsheth/money-agent/backend/capture"
)

// An answer written outside the app (a Claude session doing a backfill's model work, package
// external) is held to the same checks as a model's: the task's schema, every x-literal value
// printed in the input, and the task's confidence floor. Code turns it into values, as for a model.

// SMSTask is what the external processor gets for an sms_parse item: the same instructions and
// output schema the models get.
func SMSTask() (system string, schema json.RawMessage) { return smsSystem, smsSchema }

// CheckOutput validates an answer to a JSON task against the schema and the input it was read from.
func CheckOutput(cfg *Config, task string, schemaRaw json.RawMessage, input string, out json.RawMessage) error {
	sch, err := compileSchema(schemaRaw)
	if err != nil {
		return err
	}
	t := Task{ID: task}
	if cfg == nil {
		cfg, _ = DefaultConfig()
	}
	if cfg != nil {
		if ct, ok := cfg.Tasks[task]; ok {
			t = ct
		}
	}
	rec := callRecord{}
	return validate(t, Request{Kind: KindJSON, Input: input}, Response{Output: out}, sch, &rec)
}

// ExternalSMS checks an external sms_parse answer for the message (sender, redacted text) and
// returns the reading: nil when it is not a transaction.
func ExternalSMS(cfg *Config, sender, text string, out json.RawMessage) (*capture.Parsed, float64, error) {
	if err := CheckOutput(cfg, "sms_parse", smsSchema, SMSInput(sender, text), out); err != nil {
		return nil, 0, err
	}
	return smsFromOutput(out)
}

// CleanDecision checks a decide answer against the questions asked: every question answered, only
// listed options kept, each choice question's probabilities summing to 1.
func CleanDecision(qs []Question, got map[string]map[string]float64) (map[string]map[string]float64, error) {
	if err := checkQuestions(qs); err != nil {
		return nil, err
	}
	if got == nil {
		return nil, errors.New("no decision")
	}
	d, err := cleanDecision(qs, got)
	if err != nil {
		return nil, fmt.Errorf("decision: %w", err)
	}
	return d, nil
}
