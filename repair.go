package agentkit

import (
	"context"
	"fmt"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// RepairDanglingCalls implements the dangling tool-call repair of
// Bab 5: function calls stored in a thread's history that never
// received a function response (because a run was interrupted) are
// closed with a synthetic function response before the next turn,
// so the model never sees an unanswered call.
//
// A thread whose last event requests tool confirmations is left
// alone: those calls are not dangling, they are waiting for a
// HITL resume.
func RepairDanglingCalls(ctx context.Context, store SessionStore, agentName, scopeHash, threadID string) (int, error) {
	hs, ok := store.(SessionHistoryStore)
	if !ok {
		return 0, nil
	}
	events, err := hs.History(ctx, agentName, scopeHash, threadID)
	if err != nil {
		return 0, err
	}
	if len(events) == 0 {
		return 0, nil
	}
	// Pending HITL confirmations are NOT dangling: the original
	// call awaits a resume, and the synthetic
	// adk_request_confirmation call that carries the prompt must
	// stay unanswered until the user's decision arrives — closing
	// it with a synthetic response would consume the resume.
	pending := map[string]bool{}
	for _, ev := range events {
		for id := range ev.Actions.RequestedToolConfirmations {
			pending[id] = true
		}
	}
	answered := map[string]bool{}
	var calls []*genai.FunctionCall
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p.FunctionCall != nil && p.FunctionCall.ID != "" {
				calls = append(calls, p.FunctionCall)
			}
			if p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
				answered[p.FunctionResponse.ID] = true
			}
		}
	}
	var missing []*genai.FunctionCall
	for _, c := range calls {
		if answered[c.ID] || pending[c.ID] || c.Name == toolconfirmation.FunctionCallName {
			continue
		}
		missing = append(missing, c)
	}
	if len(missing) == 0 {
		return 0, nil
	}
	resp, err := store.Get(ctx, &session.GetRequest{AppName: agentName, UserID: scopeHash, SessionID: threadID})
	if err != nil {
		return 0, err
	}
	parts := make([]*genai.Part, 0, len(missing))
	for _, c := range missing {
		parts = append(parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{
			ID:   c.ID,
			Name: c.Name,
			Response: map[string]any{
				"error": "interrupted before a result was produced; closed by agentkit dangling-call repair",
			},
		}})
	}
	ev := session.NewEvent(ctx, "")
	ev.Author = "user"
	ev.Content = &genai.Content{Role: genai.RoleUser, Parts: parts}
	if err := store.AppendEvent(ctx, resp.Session, ev); err != nil {
		return 0, fmt.Errorf("agentkit: append repair event: %w", err)
	}
	return len(missing), nil
}
