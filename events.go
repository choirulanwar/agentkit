package agentkit

import "time"

// EventType names follow the AG-UI protocol (Bab 7.2).
type EventType string

const (
	EventRunStarted    EventType = "RUN_STARTED"
	EventRunFinished   EventType = "RUN_FINISHED"
	EventRunError      EventType = "RUN_ERROR"
	EventTextStart     EventType = "TEXT_MESSAGE_START"
	EventTextContent   EventType = "TEXT_MESSAGE_CONTENT"
	EventTextEnd       EventType = "TEXT_MESSAGE_END"
	EventToolCallStart EventType = "TOOL_CALL_START"
	EventToolCallArgs  EventType = "TOOL_CALL_ARGS"
	EventToolCallEnd   EventType = "TOOL_CALL_END"
	EventToolResult    EventType = "TOOL_CALL_RESULT"
	EventInterrupt     EventType = "INTERRUPT"
	EventStateSnapshot EventType = "STATE_SNAPSHOT"
	// EventRunSummary is an agentkit notification delivered through
	// Config.OnEvent at the end of a run, carrying metering (Bab 8.8).
	EventRunSummary EventType = "AGENTKIT_RUN_SUMMARY"
	// EventApprovalRequested is an agentkit notification delivered
	// through Config.OnEvent when a run pauses for HITL approval.
	EventApprovalRequested EventType = "AGENTKIT_APPROVAL_REQUESTED"
	// EventSubagentCompleted is an agentkit notification delivered
	// through Config.OnEvent when a subagent finishes.
	EventSubagentCompleted EventType = "AGENTKIT_SUBAGENT_COMPLETED"
	// EventSkillLoaded is an agentkit notification delivered through
	// Config.OnEvent when a skill body is loaded into a thread.
	EventSkillLoaded EventType = "AGENTKIT_SKILL_LOADED"
)

// Event is one item of a run's event stream — the same shape the
// headless Run yields and Config.OnEvent receives.
type Event struct {
	Type       EventType      `json:"type"`
	RunID      string         `json:"runId,omitempty"`
	ThreadID   string         `json:"threadId,omitempty"`
	MessageID  string         `json:"messageId,omitempty"`
	ToolCallID string         `json:"toolCallId,omitempty"`
	ToolName   string         `json:"toolName,omitempty"`
	Text       string         `json:"text,omitempty"`
	Args       map[string]any `json:"args,omitempty"`
	Result     map[string]any `json:"result,omitempty"`
	Error      string         `json:"error,omitempty"`
	// Reason qualifies RUN_ERROR: "budget" | "cancelled" | "error".
	Reason   string       `json:"reason,omitempty"`
	Metering *RunMetering `json:"metering,omitempty"`
	// Interrupt carries the pending HITL confirmations for
	// EventInterrupt / EventApprovalRequested: original tool call
	// ID -> hint.
	Interrupt map[string]string `json:"interrupt,omitempty"`
	Timestamp time.Time         `json:"timestamp"`
}

// RunMetering is the per-run metering summary of Bab 8.8.
type RunMetering struct {
	Agent              string           `json:"agent"`
	Provider           string           `json:"provider,omitempty"`
	Model              string           `json:"model,omitempty"`
	TokensByRole       map[string]int64 `json:"tokensByRole"`
	TotalTokens        int64            `json:"totalTokens"`
	SessionTotalTokens int64            `json:"sessionTotalTokens"`
	ToolsCalled        []string         `json:"toolsCalled"`
	DurationMillis     int64            `json:"durationMillis"`
}
