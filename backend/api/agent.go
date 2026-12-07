package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/dictation"
)

func (s *Server) agentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /ask", s.agentCall(s.ask))
	mux.HandleFunc("POST /agent/cards/{id}/reply", s.agentCall(s.replyCard))
	mux.HandleFunc("GET /agent/actions", s.agentCall(s.agentActions))
	mux.HandleFunc("POST /agent/actions/{id}/undo", s.agentCall(s.undoAgentAction))
}

// agentCall authenticates the phone and runs h outside any transaction: a model loop runs for
// seconds, and the agent opens its own short transactions.
func (s *Server) agentCall(h deviceHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		c, err := auth.Device(ctx, s.Sys, r, s.now())
		if err != nil {
			s.fail(w, err)
			return
		}
		status, out, err := h(ctx, c, r)
		if err != nil {
			s.fail(w, agentErr(err))
			return
		}
		writeJSON(w, status, out)
	}
}

func agentErr(err error) error {
	switch {
	case errors.Is(err, agent.ErrNotFound):
		return apiErr{404, "not found"}
	case errors.Is(err, agent.ErrInvalid):
		return apiErr{400, err.Error()}
	case errors.Is(err, agent.ErrNoModel):
		return apiErr{503, err.Error()}
	}
	return err
}

// agentService is the configured agent, else one without models (no Ask, no passes).
func (s *Server) agentService() *agent.Agent {
	if s.Agent != nil {
		return s.Agent
	}
	return &agent.Agent{Sys: s.Sys, App: s.App, Now: s.Now, Log: s.Log}
}

// ask: POST /ask {question, conversation_id?, deep?}. The agent answers with its tools over what the
// member may see. Without a model it falls back to dictation's fixed questions.
func (s *Server) ask(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	var req agent.AskRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	ans, err := s.agentService().Ask(ctx, c.HouseholdID, c.MemberID, req)
	if errors.Is(err, agent.ErrNoModel) {
		res, derr := s.dictationService().Submit(ctx, capture.Caller{HouseholdID: c.HouseholdID, MemberID: c.MemberID, DeviceID: c.DeviceID},
			dictation.Request{Transcript: req.Question})
		if derr != nil {
			return 0, nil, familyErr(derr)
		}
		text, _ := res.Result["answer"].(string)
		if text == "" {
			text = "I can only answer simple totals right now, like “how much on food this month?”"
		}
		return 200, agent.Answer{Answer: text, EntryIDs: []int64{}}, nil
	}
	if err != nil {
		return 0, nil, err
	}
	return 200, ans, nil
}

// replyCard: POST /agent/cards/{id}/reply {option?, text?}: the member's answer to an agent card.
func (s *Server) replyCard(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	var req agent.ReplyRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	ans, err := s.agentService().Reply(ctx, c.HouseholdID, c.MemberID, id, req)
	if err != nil {
		return 0, nil, err
	}
	return 200, ans, nil
}

// agentActions: GET /agent/actions?limit=: what the agent did for the member, newest first.
func (s *Server) agentActions(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := s.agentService().Actions(ctx, c.HouseholdID, c.MemberID, limit)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"actions": list}, nil
}

// undoAgentAction: POST /agent/actions/{id}/undo.
func (s *Server) undoAgentAction(ctx context.Context, c auth.Caller, r *http.Request) (int, any, error) {
	id, err := pathID(r)
	if err != nil {
		return 0, nil, err
	}
	x, err := s.agentService().Undo(ctx, c.HouseholdID, c.MemberID, id)
	if err != nil {
		return 0, nil, err
	}
	return 200, x, nil
}
