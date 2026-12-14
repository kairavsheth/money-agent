package router

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// FromEnv builds the router with the shipped models.yaml and tasks.yaml. A provider is enabled only
// when its credentials are set; without any, every call fails over to the owner (money tasks) or
// returns ErrNoAnswer.
//
//	ANTHROPIC_API_KEY                         Claude API (its provider is commented out in models.yaml)
//	WORKERS_AI_ACCOUNT_ID, WORKERS_AI_TOKEN   Cloudflare Workers AI (Gemma 4, embeddings, Whisper, gpt-oss, Clef)
//	BEDROCK_API_KEY, or                       Amazon Bedrock (Claude, GPT-6, gpt-oss, open weights); BEDROCK_REGION
//	BEDROCK_ACCESS_KEY_ID + BEDROCK_SECRET_ACCESS_KEY (+ BEDROCK_SESSION_TOKEN)   defaults to ap-south-1
//	AI_GATEWAY_API_KEY                        Vercel AI Gateway (backup route for Gemma, gpt-oss, Qwen3
//	                                          embeddings, GPT models); AI_GATEWAY_ZDR=1 also demands zero retention
func FromEnv(getenv func(string) string, sys *pgxpool.Pool, log *slog.Logger) (*Router, error) {
	cfg, err := DefaultConfig()
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Timeout: 3 * time.Minute}
	providers := map[string]Provider{}
	if k := getenv("ANTHROPIC_API_KEY"); k != "" {
		providers["anthropic"] = &Anthropic{APIKey: k, BaseURL: getenv("ANTHROPIC_BASE_URL"), HTTP: hc}
	}
	if a, t := getenv("WORKERS_AI_ACCOUNT_ID"), getenv("WORKERS_AI_TOKEN"); a != "" && t != "" {
		providers["workers_ai"] = &WorkersAI{AccountID: a, Token: t, BaseURL: getenv("WORKERS_AI_BASE_URL"), HTTP: hc}
	}
	if b := bedrockFromEnv(getenv, hc); b != nil {
		providers["bedrock"] = b
	}
	if k := getenv("AI_GATEWAY_API_KEY"); k != "" {
		providers["vercel"] = &Vercel{APIKey: k, BaseURL: getenv("AI_GATEWAY_BASE_URL"),
			ZDR: getenv("AI_GATEWAY_ZDR") == "1", HTTP: hc}
	}
	return &Router{Cfg: cfg, Sys: sys, Providers: providers, Log: log}, nil
}

// bedrockFromEnv returns the Bedrock client, or nil when neither an API key nor a full access-key
// pair is set. The variables are BEDROCK_-prefixed so they never mix with other AWS-SDK users.
func bedrockFromEnv(getenv func(string) string, hc *http.Client) *Bedrock {
	b := &Bedrock{
		Region:          getenv("BEDROCK_REGION"),
		APIKey:          getenv("BEDROCK_API_KEY"),
		AccessKeyID:     getenv("BEDROCK_ACCESS_KEY_ID"),
		SecretAccessKey: getenv("BEDROCK_SECRET_ACCESS_KEY"),
		SessionToken:    getenv("BEDROCK_SESSION_TOKEN"),
		BaseURL:         getenv("BEDROCK_BASE_URL"),
		HTTP:            hc,
	}
	if b.APIKey == "" && (b.AccessKeyID == "" || b.SecretAccessKey == "") {
		return nil
	}
	return b
}
