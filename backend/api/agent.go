package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/kairavsheth/money-agent/backend/agent"
	"github.com/kairavsheth/money-agent/backend/auth"
	"github.com/kairavsheth/money-agent/backend/capture"
	"github.com/kairavsheth/money-agent/backend/db"
	"github.com/kairavsheth/money-agent/backend/dictation"
	"github.com/kairavsheth/money-agent/backend/home"
	"github.com/kairavsheth/money-agent/backend/sources"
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
	ag := &agent.Agent{Sys: s.Sys, App: s.App, Now: s.Now, Log: s.Log}
	if s.Agent != nil {
		ag = s.Agent
	}
	if ag.Splitwise == nil && s.Tick != nil && s.Tick.Splitwise != nil {
		// Approved settle-ups write through the same connections the Splitwise jobs read.
		c := *ag
		c.Splitwise = s.Tick.Splitwise
		ag = &c
	}
	return ag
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
	entries, err := s.citedRows(ctx, c, ans.EntryIDs)
	if err != nil {
		return 0, nil, err
	}
	return 200, askOut{Answer: ans, Entries: entries, Blocks: home.AskBlocks(entries, ans.View)}, nil
}

// askOut is an answer with the rows it cites, so the app shows them without another call, and the
// blocks drawn under it: every figure in them is worked out here from rows the member may see.
type askOut struct {
	agent.Answer
	Entries []home.Row   `json:"entries"`
	Blocks  []home.Block `json:"blocks"`
}

// citedRows are the History rows of entry ids, as the member sees them, with their source icons.
func (s *Server) citedRows(ctx context.Context, c auth.Caller, ids []int64) ([]home.Row, error) {
	rows := []home.Row{}
	if len(ids) == 0 {
		return rows, nil
	}
	err := db.AsMember(ctx, s.App, c.HouseholdID, c.MemberID, func(tx pgx.Tx) error {
		var err error
		rows, err = home.Entries(ctx, tx, ids)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, s.badgeRows(ctx, c.HouseholdID, rows)
}

// badgeRows puts source icons and the place on rows the member may already see.
func (s *Server) badgeRows(ctx context.Context, hh int64, rows []home.Row) error {
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.EntryID
	}
	badges, err := sources.ForEntries(ctx, s.Sys, hh, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		if b, ok := badges[rows[i].EntryID]; ok {
			rows[i].Sources, rows[i].Place = b.Sources, b.Place
		}
	}
	return nil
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
