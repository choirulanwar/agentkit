package agentkit

import (
	"context"
	"fmt"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// ACP external spawners (Bab 8.4, OPTIONAL): an external agent
// runtime (Claude Code, Codex, …) driven as a subagent through
// the Agent Client Protocol. agentkit defines the seam only: a
// host registers an ExternalSpawner via Config.ExternalSpawner;
// without one, ACP-mode subagents resolve to StubSpawner, whose
// every call fails with a clear not-implemented error. A real ACP
// client is deliberately NOT part of this module yet.

// ExternalSpawner runs one delegated task on an external agent
// runtime and returns its final output.
type ExternalSpawner interface {
	Spawn(ctx context.Context, def SubagentDef, task string) (string, error)
}

// StubSpawner is the default ExternalSpawner: it implements the
// interface but performs no work, so an ACP subagent call surfaces
// an honest error to the parent model instead of pretending.
type StubSpawner struct{}

func (StubSpawner) Spawn(ctx context.Context, def SubagentDef, task string) (string, error) {
	return "", fmt.Errorf("agentkit: ACP external spawner not implemented (subagent %q); register Config.ExternalSpawner to enable mode=acp", def.Name)
}

type acpTaskArgs struct {
	Task string `json:"task"`
}

// acpSubagentTool exposes one ACP-mode subagent definition as a
// tool delegating to the Kit's spawner.
func (k *Kit) acpSubagentTool(def SubagentDef) (tool.Tool, error) {
	spawner := k.cfg.ExternalSpawner
	if spawner == nil {
		spawner = StubSpawner{}
	}
	return functiontool.New(functiontool.Config{
		Name:        def.Name,
		Description: def.Description + " (external ACP subagent)",
	}, func(ctx agent.Context, args acpTaskArgs) (map[string]any, error) {
		out, err := spawner.Spawn(ctx, def, args.Task)
		if err != nil {
			return map[string]any{"completed": false, "error": err.Error()}, nil
		}
		return map[string]any{"completed": true, "output": out}, nil
	})
}
