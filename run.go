package agentkit

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

// Part is one multimodal part of a user message (Bab 8.9). Kind is
// "text" | "image" | "audio" | "video" | "document". URL parts are
// passed to the provider as file references; Data parts carry
// base64 inline data with a MIME type.
type Part struct {
	Kind     string `json:"kind"`
	Text     string `json:"text,omitempty"`
	URL      string `json:"url,omitempty"`
	Data     string `json:"data,omitempty"` // base64
	MimeType string `json:"mimeType,omitempty"`
}

// ResumeDecision answers one pending HITL confirmation (Bab 8.7).
type ResumeDecision struct {
	Confirmed bool `json:"confirmed"`
}

// RunRequest is one headless run (Bab 4).
type RunRequest struct {
	ScopeID   string // host scope; hashed into the session key
	ThreadID  string // empty = new thread
	Workspace string // empty = Root/workspaces/<scopeHash>
	Message   string
	Parts     []Part
	// Resume, when non-empty, answers pending tool confirmations
	// instead of sending a new user message.
	Resume []ResumeDecision
}

// Run executes one turn headlessly and yields the run's events in
// AG-UI shape (Bab 4, Bab 7.2). The run is retried once at the run
// layer when it fails transiently before producing any event
// (Bab 8.1).
func (a *Agent) Run(ctx context.Context, req RunRequest) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		for attempt := 0; ; attempt++ {
			produced, err := a.runOnce(ctx, req, yield)
			if err == nil {
				return
			}
			if produced || attempt >= 1 || !IsTransientError(err) {
				yield(Event{Type: EventRunError, ThreadID: req.ThreadID, Error: err.Error(), Reason: runErrorReason(err), Timestamp: time.Now()}, err)
				return
			}
			a.kit.logger.Warn("agentkit: transient run failure before output, retrying run", "agent", a.def.Key(), "err", err)
			if serr := sleepCtx(ctx, retryBackoff(attempt)); serr != nil {
				yield(Event{Type: EventRunError, ThreadID: req.ThreadID, Error: serr.Error(), Reason: runErrorReason(serr), Timestamp: time.Now()}, serr)
				return
			}
		}
	}
}

func runErrorReason(err error) string {
	switch {
	case errors.Is(err, ErrBudgetExceeded):
		return "budget"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "cancelled"
	default:
		return "error"
	}
}

// runOnce performs a single run attempt. It reports whether any
// event was yielded before an error.
func (a *Agent) runOnce(ctx context.Context, req RunRequest, yield func(Event, error) bool) (bool, error) {
	k := a.kit
	scopeHash := ScopeHash(req.ScopeID)
	threadID := req.ThreadID
	if threadID == "" {
		threadID = uuid.NewString()
	}
	runID := uuid.NewString()

	assembled, err := k.assemble(ctx, a.def)
	if err != nil {
		return false, err
	}

	// Ensure the session exists, pinning the workspace when asked.
	if _, err := k.store.Get(ctx, &session.GetRequest{AppName: a.def.Key(), UserID: scopeHash, SessionID: threadID}); err != nil {
		state := map[string]any{}
		if req.Workspace != "" {
			state[workspaceStateKey] = req.Workspace
		}
		if _, err := k.store.Create(ctx, &session.CreateRequest{
			AppName: a.def.Key(), UserID: scopeHash, SessionID: threadID, State: state,
		}); err != nil {
			return false, fmt.Errorf("agentkit: create session: %w", err)
		}
	}

	workspace := req.Workspace
	if workspace == "" {
		workspace = fmt.Sprintf("%s/workspaces/%s", k.root, scopeHash)
	}
	_ = os.MkdirAll(workspace, 0o755)

	rs := k.runs.begin(a.def.Key(), scopeHash, threadID, workspace)
	defer k.runs.end(a.def.Key(), scopeHash, threadID)
	if us, ok := k.store.(SessionUsageStore); ok {
		if total, err := us.SessionUsage(ctx, a.def.Key(), scopeHash, threadID); err == nil {
			rs.sessionBase = total
		}
	}

	// Bab 5 pre-turn maintenance: dangling-call repair, then
	// autocompact when the history crossed the threshold.
	if _, err := RepairDanglingCalls(ctx, k.store, a.def.Key(), scopeHash, threadID); err != nil {
		k.logger.Warn("agentkit: dangling-call repair failed", "err", err)
	}
	window := DefaultContextWindow
	if resolved, err := k.resolveRole(ctx, a.def.ModelRole); err == nil && resolved.ContextWindow > 0 {
		window = resolved.ContextWindow
	}
	if _, err := k.maybeAutocompact(ctx, a.def.Key(), scopeHash, threadID, window); err != nil {
		k.logger.Warn("agentkit: autocompact failed", "err", err)
	}

	msg, err := a.buildUserMessage(ctx, req)
	if err != nil {
		return false, err
	}

	r, err := runner.New(runner.Config{
		AppName:           a.def.Key(),
		Agent:             assembled.agent,
		SessionService:    k.store,
		AutoCreateSession: true,
	})
	if err != nil {
		return false, err
	}

	emit := func(ev Event) bool {
		ev.RunID = runID
		if ev.ThreadID == "" {
			ev.ThreadID = threadID
		}
		ev.Timestamp = time.Now()
		k.emit(ev)
		return yield(ev, nil)
	}
	produced := false
	if !emit(Event{Type: EventRunStarted}) {
		return true, nil
	}
	produced = true

	conv := &eventConverter{}
	var runErr error
	// StreamingModeSSE: without it ADK calls the model with
	// stream=false and the whole reply arrives as one lump, even
	// though the transport and converter already handle deltas.
	// Team turns and subagents funnel through this same Run, so
	// this is the only call site that needs it.
	for ev, err := range r.Run(ctx, scopeHash, threadID, msg, agent.RunConfig{StreamingMode: agent.StreamingModeSSE}) {
		if err != nil {
			runErr = err
			break
		}
		for _, out := range conv.convert(ev) {
			if out.Type == EventInterrupt {
				k.emit(Event{Type: EventApprovalRequested, RunID: runID, ThreadID: threadID, Interrupt: out.Interrupt, Timestamp: time.Now()})
			}
			if !emit(out) {
				return produced, nil
			}
		}
	}

	// Persist session usage + emit the metering summary (Bab 8.8).
	byRole, total, tools := rs.totals()
	metering := &RunMetering{
		Agent: a.def.Key(), Provider: rs.providerName, Model: rs.modelName,
		TokensByRole: byRole, TotalTokens: total,
		SessionTotalTokens: rs.sessionBase + total,
		ToolsCalled:        tools,
		DurationMillis:     time.Since(rs.startedAt).Milliseconds(),
	}
	if us, ok := k.store.(SessionUsageStore); ok {
		_ = us.RecordSessionUsage(ctx, a.def.Key(), scopeHash, threadID, rs.sessionBase+total)
	}
	k.emit(Event{Type: EventRunSummary, RunID: runID, ThreadID: threadID, Metering: metering, Timestamp: time.Now()})

	if runErr != nil {
		return produced, runErr
	}
	emit(Event{Type: EventRunFinished, Metering: metering})
	return produced, nil
}

// pendingConfirmationIDs returns the IDs of the thread's
// unanswered adk_request_confirmation calls, in history order.
func (a *Agent) pendingConfirmationIDs(ctx context.Context, req RunRequest) []string {
	hs, ok := a.kit.store.(SessionHistoryStore)
	if !ok {
		return nil
	}
	events, err := hs.History(ctx, a.def.Key(), ScopeHash(req.ScopeID), req.ThreadID)
	if err != nil {
		return nil
	}
	answered := map[string]bool{}
	var ids []string
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
				answered[p.FunctionResponse.ID] = true
			}
		}
	}
	for _, ev := range events {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p.FunctionCall != nil && p.FunctionCall.Name == toolconfirmation.FunctionCallName && p.FunctionCall.ID != "" && !answered[p.FunctionCall.ID] {
				ids = append(ids, p.FunctionCall.ID)
			}
		}
	}
	return ids
}

// buildUserMessage converts a RunRequest into the ADK user content,
// handling resume decisions and the /skill-name prefix (Bab 6.2).
func (a *Agent) buildUserMessage(ctx context.Context, req RunRequest) (*genai.Content, error) {
	k := a.kit
	if len(req.Resume) > 0 {
		// ADK pairs a confirmation response with its pending
		// adk_request_confirmation call BY ID: the response must
		// carry the confirmation call's ID or the tool never
		// resumes. Pair decisions with pending calls in order.
		pending := a.pendingConfirmationIDs(ctx, req)
		parts := make([]*genai.Part, 0, len(req.Resume))
		for i, d := range req.Resume {
			id := ""
			if i < len(pending) {
				id = pending[i]
			}
			parts = append(parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{
				ID:       id,
				Name:     toolconfirmation.FunctionCallName,
				Response: map[string]any{"confirmed": d.Confirmed},
			}})
		}
		return &genai.Content{Role: genai.RoleUser, Parts: parts}, nil
	}
	text := req.Message
	skills := k.Skills()
	if name, rest, ok := parseSkillPrefix(text, skills); ok {
		if sk, found := FindSkill(skills, name); found {
			text = fmt.Sprintf("[Skill %q loaded via /%s]\n%s\n\n%s", sk.Name, sk.Name, sk.Body, rest)
			k.emit(Event{Type: EventSkillLoaded, ThreadID: req.ThreadID, ToolName: sk.Name, Timestamp: time.Now()})
		}
	}
	parts := make([]*genai.Part, 0, len(req.Parts)+1)
	if text != "" {
		parts = append(parts, &genai.Part{Text: text})
	}
	for _, p := range req.Parts {
		gp, err := partToGenai(p)
		if err != nil {
			return nil, err
		}
		if gp != nil {
			parts = append(parts, gp)
		}
	}
	if len(parts) == 0 {
		parts = append(parts, &genai.Part{Text: ""})
	}
	return &genai.Content{Role: genai.RoleUser, Parts: parts}, nil
}

// partToGenai converts one agentkit Part into a genai.Part without
// altering its content (Bab 8.9 pass-through).
func partToGenai(p Part) (*genai.Part, error) {
	switch strings.ToLower(p.Kind) {
	case "text":
		return &genai.Part{Text: p.Text}, nil
	case "image", "audio", "video", "document", "":
		if p.URL != "" {
			return &genai.Part{FileData: &genai.FileData{FileURI: p.URL, MIMEType: p.MimeType}}, nil
		}
		if p.Data != "" {
			raw, err := base64.StdEncoding.DecodeString(p.Data)
			if err != nil {
				return nil, fmt.Errorf("agentkit: part data is not base64: %w", err)
			}
			return &genai.Part{InlineData: &genai.Blob{Data: raw, MIMEType: p.MimeType}}, nil
		}
		if p.Text != "" {
			return &genai.Part{Text: p.Text}, nil
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("agentkit: unknown part kind %q", p.Kind)
	}
}

// eventConverter turns ADK session events into AG-UI-shaped
// agentkit events (Bab 7.2).
//
// Streaming semantics (ADK v2.8): with StreamingModeSSE the model
// yields Partial events carrying text DELTAS, then one final
// non-partial event carrying the AGGREGATED content, all sharing
// one event ID (base_flow generateContent). Emitting both verbatim
// would double the text for a frontend accumulating
// TEXT_MESSAGE_CONTENT, so the converter tracks the visible text
// already streamed per event ID and, on the final event, emits
// only the unseen suffix. Thought parts are never visible text.
// Function calls are emitted only from final events (partial
// chunks may carry incomplete args) and deduplicated by call ID.
type eventConverter struct {
	openText  map[string]bool
	streamed  map[string]string // event ID -> visible text already emitted from partials
	seenCalls map[string]bool
	seenInter map[string]bool
}

func (c *eventConverter) convert(ev *session.Event) []Event {
	var out []Event
	if c.seenInter == nil {
		c.seenInter = map[string]bool{}
	}
	if len(ev.Actions.RequestedToolConfirmations) > 0 {
		interrupts := map[string]string{}
		for callID, conf := range ev.Actions.RequestedToolConfirmations {
			if !c.seenInter[callID] {
				c.seenInter[callID] = true
				interrupts[callID] = conf.Hint
			}
		}
		if len(interrupts) > 0 {
			out = append(out, Event{Type: EventInterrupt, Interrupt: interrupts})
		}
	}
	if ev.Content == nil {
		return out
	}
	if c.openText == nil {
		c.openText = map[string]bool{}
		c.streamed = map[string]string{}
		c.seenCalls = map[string]bool{}
	}

	// On the final event, work out the unseen text suffix up
	// front: final visible text minus what partials delivered.
	// If the final text does not extend the streamed text
	// (provider rewrote it), the streamed text stands and
	// nothing more is emitted — never a duplicate.
	finalDelta := ""
	if !ev.Partial {
		var finalText strings.Builder
		for _, p := range ev.Content.Parts {
			if p.Text != "" && !p.Thought {
				finalText.WriteString(p.Text)
			}
		}
		if rest, ok := strings.CutPrefix(finalText.String(), c.streamed[ev.ID]); ok {
			finalDelta = rest
		}
	}

	textEmitted := false
	for _, p := range ev.Content.Parts {
		switch {
		case p.Text != "" && !p.Thought:
			if ev.Partial {
				if !c.openText[ev.ID] {
					out = append(out, Event{Type: EventTextStart, MessageID: ev.ID})
					c.openText[ev.ID] = true
				}
				out = append(out, Event{Type: EventTextContent, MessageID: ev.ID, Text: p.Text})
				c.streamed[ev.ID] += p.Text
			} else if !textEmitted {
				textEmitted = true
				if finalDelta != "" {
					if !c.openText[ev.ID] {
						out = append(out, Event{Type: EventTextStart, MessageID: ev.ID})
						c.openText[ev.ID] = true
					}
					out = append(out, Event{Type: EventTextContent, MessageID: ev.ID, Text: finalDelta})
				}
			}
		case p.FunctionCall != nil:
			if ev.Partial {
				continue // incomplete args; the final event carries the call
			}
			if p.FunctionCall.ID != "" {
				if c.seenCalls[p.FunctionCall.ID] {
					continue
				}
				c.seenCalls[p.FunctionCall.ID] = true
			}
			out = append(out,
				Event{Type: EventToolCallStart, ToolCallID: p.FunctionCall.ID, ToolName: p.FunctionCall.Name},
				Event{Type: EventToolCallArgs, ToolCallID: p.FunctionCall.ID, ToolName: p.FunctionCall.Name, Args: p.FunctionCall.Args},
				Event{Type: EventToolCallEnd, ToolCallID: p.FunctionCall.ID, ToolName: p.FunctionCall.Name},
			)
		case p.FunctionResponse != nil:
			if ev.Partial {
				continue
			}
			out = append(out, Event{Type: EventToolResult, ToolCallID: p.FunctionResponse.ID, ToolName: p.FunctionResponse.Name, Result: p.FunctionResponse.Response})
		}
	}
	if !ev.Partial {
		if c.openText[ev.ID] {
			out = append(out, Event{Type: EventTextEnd, MessageID: ev.ID})
			delete(c.openText, ev.ID)
		}
		// Keep streamed[ev.ID] as a tombstone: event IDs are
		// unique per model response, and retaining it makes a
		// repeated final event emit nothing instead of the
		// full text again. Record what the final delivered so
		// the suffix math stays exact.
		if finalDelta != "" {
			c.streamed[ev.ID] += finalDelta
		}
	}
	return out
}
