package agentkit

import (
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
)

// Callbacks are the host's before/after hooks (Bab 8.6). They use
// the ADK callback signatures directly: a callback may observe,
// mutate the request/result, or cancel by returning an error (or,
// for before-callbacks, a replacement response). agentkit composes
// its own internal callbacks (compactor, metering, policy, shell
// hooks) alongside these; host callbacks run after agentkit's
// before-callbacks and before its after-callbacks.
type Callbacks struct {
	BeforeModel llmagent.BeforeModelCallback
	AfterModel  llmagent.AfterModelCallback
	BeforeTool  llmagent.BeforeToolCallback
	AfterTool   llmagent.AfterToolCallback
	BeforeTurn  agent.BeforeAgentCallback
	AfterTurn   agent.AfterAgentCallback
}
