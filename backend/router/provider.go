package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// Kind is what a call produces. It follows from the task's needs: embeddings, asr, or else JSON.
type Kind string

const (
	KindJSON  Kind = "json"  // structured output validated against a JSON schema
	KindEmbed Kind = "embed" // a vector for the input text
	KindASR   Kind = "asr"   // a transcript of Audio
	// KindDecide: a System One decision model (Clef, Jev): typed questions answered with a
	// probability for every allowed option, no text (decide.go).
	KindDecide Kind = "decide"
)

// Request is one call to one model. Input is redacted text: nothing unredacted ever reaches here.
type Request struct {
	Model     Model
	Kind      Kind
	System    string          // instructions; never contains user data
	Input     string          // the redacted source text (or the text to embed)
	Schema    json.RawMessage // KindJSON: the JSON schema the output must match
	MaxTokens int             // output cap; 0 means the provider's default for the model
	Audio     []byte          // KindASR
	AudioMIME string          // KindASR, e.g. "audio/ogg"
	Questions []Question      // KindDecide: Input is the state
}

// Response is what a provider returns. Usage figures come from the provider when it reports them.
type Response struct {
	Output    json.RawMessage // KindJSON: the JSON object; KindASR: a JSON string of the transcript
	Embedding []float32       // KindEmbed
	TokensIn  int
	TokensOut int
	AudioMS   int64 // KindASR: length of the audio, for per-minute pricing
	// Decision (KindDecide): question name -> option id -> probability, read from the provider's
	// answer. The router keeps only the options the question listed.
	Decision map[string]map[string]float64
}

// Provider calls one vendor's API. Implementations do no retries and no fallbacks: stepping up to
// another model is the router's job.
type Provider interface {
	Call(ctx context.Context, req Request) (Response, error)
}

// ProviderError is a failed call. RateLimited counts toward the model's quota, not its circuit breaker.
type ProviderError struct {
	Provider    string
	Status      int // HTTP status, 0 for transport errors
	RateLimited bool
	Msg         string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("%s: status %d: %s", e.Provider, e.Status, e.Msg)
}

func isRateLimited(err error) bool {
	var pe *ProviderError
	return errors.As(err, &pe) && pe.RateLimited
}
