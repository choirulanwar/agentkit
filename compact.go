package agentkit

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// AutocompactThreshold is the fraction of a model's context window
// at which autocompact fires (Bab 5).
const AutocompactThreshold = 0.80

// estimateEventTokens is the spike's token estimator: ~4 chars per
// token over text, function-call args and function-response bodies.
// Metered usage from the previous run (when present) is folded in
// by the caller through the recorded session usage.
func estimateEventTokens(events []*session.Event) int64 {
	var chars int64
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			chars += int64(len(p.Text))
			if p.FunctionCall != nil {
				chars += int64(len(fmt.Sprint(p.FunctionCall.Args)))
			}
			if p.FunctionResponse != nil {
				chars += int64(len(fmt.Sprint(p.FunctionResponse.Response)))
			}
		}
	}
	return chars / 4
}

// maybeAutocompact compacts a thread's history when its estimated
// size crosses AutocompactThreshold of the agent model's context
// window (Bab 5): older events are summarized by the smol role into
// one marked summary event; the most recent events are kept intact.
// Session state — including the thread plan (Bab 8.5) — is
// preserved by the store's ReplaceEvents.
//
// Returns true when compaction ran.
func (k *Kit) maybeAutocompact(ctx context.Context, agentName, scopeHash, threadID string, window int) (bool, error) {
	replacer, ok := k.store.(SessionReplacer)
	if !ok {
		return false, nil
	}
	hs, ok := k.store.(SessionHistoryStore)
	if !ok {
		return false, nil
	}
	if window <= 0 {
		window = DefaultContextWindow
	}
	events, err := hs.History(ctx, agentName, scopeHash, threadID)
	if err != nil || len(events) < 8 {
		return false, err
	}
	est := estimateEventTokens(events)
	if est < int64(float64(window)*AutocompactThreshold) {
		return false, nil
	}
	// Keep the newest events covering roughly the last quarter of
	// the window, at least the last 4 events.
	keep := 4
	acc := int64(0)
	for i := len(events) - 1; i >= 0; i-- {
		acc += estimateEventTokens(events[i : i+1])
		if acc > int64(float64(window)*0.25) && len(events)-i >= 4 {
			keep = len(events) - i
			break
		}
		keep = len(events) - i
	}
	if keep >= len(events) {
		return false, nil
	}
	old := events[:len(events)-keep]
	recent := events[len(events)-keep:]

	summary, err := k.summarize(ctx, old)
	if err != nil {
		k.logger.Warn("agentkit: autocompact summary failed, skipping", "err", err)
		return false, nil
	}
	summaryEvent := session.NewEvent(ctx, "")
	summaryEvent.Author = "agentkit"
	summaryEvent.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{Text: fmt.Sprintf(
			"[agentkit autocompact: summary of %d earlier events]\n%s", len(old), summary)}},
	}
	newEvents := append([]*session.Event{summaryEvent}, recent...)
	if err := replacer.ReplaceEvents(ctx, agentName, scopeHash, threadID, newEvents); err != nil {
		return false, err
	}
	k.logger.Info("agentkit: autocompacted thread", "agent", agentName, "thread", threadID, "old", len(old), "kept", len(recent))
	return true, nil
}

// summarize asks the smol role to summarize a slice of history.
func (k *Kit) summarize(ctx context.Context, events []*session.Event) (string, error) {
	resolved, err := k.resolveRole(ctx, "smol")
	if err != nil {
		return "", err
	}
	if resolved.LLM == nil {
		return "", fmt.Errorf("no smol model configured")
	}
	var b strings.Builder
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			switch {
			case p.Text != "":
				fmt.Fprintf(&b, "%s: %s\n", ev.Author, p.Text)
			case p.FunctionCall != nil:
				fmt.Fprintf(&b, "%s called %s\n", ev.Author, p.FunctionCall.Name)
			case p.FunctionResponse != nil:
				fmt.Fprintf(&b, "tool %s responded\n", p.FunctionResponse.Name)
			}
		}
	}
	req := &model.LLMRequest{
		Model: resolved.ModelName,
		Contents: []*genai.Content{{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{{Text: "Summarize this conversation history compactly, preserving names, decisions, facts and open items:\n\n" + b.String()}},
		}},
	}
	var out strings.Builder
	for resp, err := range resolved.LLM.GenerateContent(ctx, req, false) {
		if err != nil {
			return "", err
		}
		if resp.Content != nil {
			for _, p := range resp.Content.Parts {
				out.WriteString(p.Text)
			}
		}
	}
	if out.Len() == 0 {
		return "", fmt.Errorf("empty summary")
	}
	return out.String(), nil
}

// CloseThread writes a closing summary of a thread using the smol
// role and appends it as a marked event (Bab 5, session close
// summary). It returns the summary text.
func (k *Kit) CloseThread(ctx context.Context, agentName, scopeID, threadID string) (string, error) {
	scopeHash := ScopeHash(scopeID)
	hs, ok := k.store.(SessionHistoryStore)
	if !ok {
		return "", fmt.Errorf("agentkit: session store does not expose history")
	}
	events, err := hs.History(ctx, agentName, scopeHash, threadID)
	if err != nil {
		return "", err
	}
	if len(events) == 0 {
		return "", fmt.Errorf("agentkit: thread %q has no history", threadID)
	}
	summary, err := k.summarize(ctx, events)
	if err != nil {
		return "", err
	}
	resp, err := k.store.Get(ctx, &session.GetRequest{AppName: agentName, UserID: scopeHash, SessionID: threadID})
	if err != nil {
		return "", err
	}
	ev := session.NewEvent(ctx, "")
	ev.Author = "agentkit"
	ev.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
		{Text: "[agentkit session summary]\n" + summary},
	}}
	if err := k.store.AppendEvent(ctx, resp.Session, ev); err != nil {
		return "", err
	}
	return summary, nil
}
