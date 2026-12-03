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
//	ANTHROPIC_API_KEY                         Claude (Haiku, Sonnet)
//	WORKERS_AI_ACCOUNT_ID, WORKERS_AI_TOKEN   Cloudflare Workers AI (Qwen3, embeddings, Whisper, gpt-oss)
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
	return &Router{Cfg: cfg, Sys: sys, Providers: providers, Log: log}, nil
}
