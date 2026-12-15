package docread

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kairavsheth/money-agent/backend/router"
)

// Models names and reads documents. RouterModels is the model router's; tests use a fake.
type Models interface {
	// Classify names the document (task pdf_classify). Below MinConfidence it answers Other.
	Classify(ctx context.Context, hh int64, subject string, in Input) (string, error)
	// Extract reads a document of a group (task pdf_extract); the answer is the schema's object,
	// already checked by the router (schema, literal values). It says which model answered.
	Extract(ctx context.Context, hh int64, subject, group string, in Input) (json.RawMessage, string, error)
}

// RouterModels runs the pdf_classify and pdf_extract tasks through the model router.
type RouterModels struct {
	R *router.Router
}

func (m RouterModels) Classify(ctx context.Context, hh int64, subject string, in Input) (string, error) {
	res, err := m.R.Run(ctx, router.Call{HouseholdID: hh, Task: "pdf_classify", Subject: subject,
		System: ClassifyInstructions, Input: ClassifyText(in), Schema: ClassifySchema})
	if err != nil {
		return "", err
	}
	kind, conf, err := ParseClassify(res.Output)
	if err != nil {
		return "", fmt.Errorf("pdf_classify output: %w", err)
	}
	if conf < MinConfidence {
		return Other, nil
	}
	return kind, nil
}

func (m RouterModels) Extract(ctx context.Context, hh int64, subject, group string, in Input) (json.RawMessage, string, error) {
	sch, ok := Schemas[group]
	if !ok {
		return nil, "", fmt.Errorf("docread: no reader for %q", group)
	}
	res, err := m.R.Run(ctx, router.Call{HouseholdID: hh, Task: "pdf_extract", Subject: subject,
		System: Instructions[group], Input: ExtractText(group, in), Schema: sch})
	if err != nil {
		return nil, "", err
	}
	return res.Output, res.Model, nil
}
