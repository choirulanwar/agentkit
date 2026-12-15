package agentkit

import (
	"context"
	"fmt"
	"strings"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/agenttool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolutils"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit/codingpack"
)

// runnableTool mirrors the structural interface the ADK flow uses
// to execute tools (Declaration + Run), so agentkit can wrap tools
// it did not construct (e.g. agenttool) for pool limiting.
type runnableTool interface {
	tool.Tool
	Declaration() *genai.FunctionDeclaration
	Run(ctx agent.Context, args any) (map[string]any, error)
}

type requestProcessor interface {
	ProcessRequest(ctx agent.Context, req *model.LLMRequest) error
}

// subagentSemaphore returns the kit-wide subagent pool semaphore.
func (k *Kit) subagentSemaphore() chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.subSem == nil {
		n := k.cfg.MaxConcurrentSubagents
		if n <= 0 {
			n = 4
		}
		k.subSem = make(chan struct{}, n)
	}
	return k.subSem
}

// subagentTools builds one tool per subagent definition (Bab 8.4):
// in-process definitions become ADK agent-as-tool children; process
// definitions (coding pack) become subprocess tools.
func (k *Kit) subagentTools(ctx context.Context, parent *AgentDef, skills []Skill, core []tool.Tool, mcpToolsets []tool.Toolset) ([]tool.Tool, error) {
	k.mu.Lock()
	subs := append([]SubagentDef(nil), k.subagents...)
	k.mu.Unlock()

	sem := k.subagentSemaphore()
	var out []tool.Tool
	for _, def := range subs {
		switch def.Mode {
		case SubagentModeACP:
			t, err := k.acpSubagentTool(def)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		case SubagentModeProcess:
			if !k.CodingPackEnabled() {
				k.logger.Debug("agentkit: process subagent skipped (coding pack off)", "subagent", def.Name)
				continue
			}
			t, err := k.processSubagentTool(def)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		default: // in-process
			// The prototype child is built once for the stable
			// declaration; the tool rebuilt on every call gets a
			// fresh model deadline (see lazySubagentTool).
			child, err := k.buildSubagentAgent(def, skills, core, mcpToolsets, parent.ToolPolicy, time.Time{})
			if err != nil {
				return nil, fmt.Errorf("subagent %q: %w", def.Name, err)
			}
			at := agenttool.New(child, nil)
			if rt, ok := at.(runnableTool); ok {
				out = append(out, lazySubagentTool{
					kit: k, def: def, skills: skills, core: core,
					mcpToolsets: mcpToolsets, sem: sem, proto: rt,
				})
			} else {
				out = append(out, at)
			}
		}
	}
	return out, nil
}

// filterTools selects tools for a subagent from its definition:
// "*" means the whole universe; otherwise only named tools.
func filterTools(def SubagentDef, universe []tool.Tool) []tool.Tool {
	if len(def.Tools) == 1 && def.Tools[0] == "*" {
		return universe
	}
	want := map[string]bool{}
	for _, n := range def.Tools {
		want[n] = true
	}
	var out []tool.Tool
	for _, t := range universe {
		if want[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}

// lazySubagentTool is the in-process subagent tool (Bab 8.4). It
// delegates Name/Description/Declaration to a prototype agenttool
// built once at assembly, but rebuilds the child agent on every
// invocation so the child's model deadline starts at the call —
// that is what enforces timeoutSeconds. The pool semaphore bounds
// concurrent executions kit-wide, as before.
type lazySubagentTool struct {
	kit         *Kit
	def         SubagentDef
	skills      []Skill
	core        []tool.Tool
	mcpToolsets []tool.Toolset
	policy      *ToolPolicy
	sem         chan struct{}
	proto       runnableTool
}

func (t lazySubagentTool) Name() string        { return t.proto.Name() }
func (t lazySubagentTool) Description() string { return t.proto.Description() }
func (t lazySubagentTool) IsLongRunning() bool { return t.proto.IsLongRunning() }
func (t lazySubagentTool) Declaration() *genai.FunctionDeclaration {
	return t.proto.Declaration()
}

func (t lazySubagentTool) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	if rp, ok := t.proto.(requestProcessor); ok {
		_, existed := req.Tools[t.Name()]
		if err := rp.ProcessRequest(ctx, req); err != nil {
			return err
		}
		if !existed && req.Tools != nil && req.Tools[t.Name()] != nil {
			req.Tools[t.Name()] = t
			return nil
		}
		return nil
	}
	return toolutils.PackTool(req, t)
}

func (t lazySubagentTool) Run(ctx agent.Context, args any) (map[string]any, error) {
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	timeout := time.Duration(t.def.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	child, err := t.kit.buildSubagentAgent(t.def, t.skills, t.core, t.mcpToolsets, t.policy, time.Now().Add(timeout))
	if err != nil {
		return nil, fmt.Errorf("subagent %q: %w", t.def.Name, err)
	}
	at := agenttool.New(child, nil)
	rt, ok := at.(runnableTool)
	if !ok {
		return nil, fmt.Errorf("subagent %q: agenttool is not runnable", t.def.Name)
	}
	return rt.Run(ctx, args)
}

// buildSubagentAgent assembles one in-process subagent: its own
// llmagent with the definition's role model and instruction, the
// filtered tool universe, and no subagents of its own (depth 1).
// When deadline is non-zero the child's model is wrapped so every
// call is cancelled at that deadline (Bab 8.4 timeoutSeconds).
func (k *Kit) buildSubagentAgent(def SubagentDef, skills []Skill, core []tool.Tool, mcpToolsets []tool.Toolset, policy *ToolPolicy, deadline time.Time) (agent.Agent, error) {
	childTools := filterTools(def, core)
	// The parent agent's ToolPolicy approval list applies inside
	// the subagent too (v0.2); its allowlist already filtered the
	// core/MCP universe the child inherits.
	confirmProvider := k.approvalProviderFor(policy)
	toolsets := []tool.Toolset{
		tool.WithConfirmation(staticToolset{name: "agentkit-subagent-" + def.Name, tools: childTools}, false, confirmProvider),
	}
	if len(def.Tools) == 1 && def.Tools[0] == "*" {
		for _, ts := range mcpToolsets {
			toolsets = append(toolsets, tool.WithConfirmation(ts, false, confirmProvider))
		}
	}
	instruction := def.Body
	if cat := SkillCatalog(skills); cat != "" && policy.Allows("use_skill") {
		instruction += "\n\n" + cat
	}
	var llm model.LLM = &resolvingModel{kit: k, role: def.Role}
	if !deadline.IsZero() {
		llm = &timeoutModel{inner: llm, deadline: deadline}
	}
	return llmagent.New(llmagent.Config{
		Name:                 def.Name,
		Description:          def.Description,
		Model:                llm,
		Instruction:          instruction,
		Toolsets:             toolsets,
		BeforeToolCallbacks:  k.beforeToolCallbacks(),
		AfterToolCallbacks:   k.afterToolCallbacks(),
		BeforeAgentCallbacks: k.beforeTurnCallbacks(),
		AfterAgentCallbacks:  k.afterTurnCallbacks(),
	})
}

// --- process-mode subagents (coding pack, Bab 8.4 + 9.2) ---

type subagentTaskArgs struct {
	Task string `json:"task"`
}

// processSubagentTool builds a tool that runs the definition's
// command as a subprocess with the task on stdin, in the run
// workspace — or in an isolated git worktree when the definition
// asks for one. Completion is validated by the parent side: exit
// code 0 and non-empty output are required.
func (k *Kit) processSubagentTool(def SubagentDef) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        def.Name,
		Description: def.Description + " (process subagent)",
	}, func(ctx agent.Context, args subagentTaskArgs) (map[string]any, error) {
		if def.Command == "" {
			return nil, fmt.Errorf("process subagent %q has no command in its definition", def.Name)
		}
		ws, err := k.workspaceFor(ctx)
		if err != nil {
			return nil, err
		}
		cwd := ws
		var cleanup func()
		if def.Worktree {
			wm := codingpack.NewWorktreeManager(ws)
			path, cl, err := wm.Create(ctx, def.Name)
			if err != nil {
				return nil, fmt.Errorf("worktree: %w", err)
			}
			cwd, cleanup = path, cl
			defer cleanup()
		}
		timeout := time.Duration(def.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 300 * time.Second
		}
		res, err := codingpack.RunProcess(ctx, cwd, def.Command, args.Task, timeout)
		if err != nil {
			return nil, err
		}
		out := strings.TrimSpace(res.Stdout)
		if res.ExitCode != 0 {
			return map[string]any{
				"completed": false,
				"exitCode":  res.ExitCode,
				"output":    out,
				"stderr":    res.Stderr,
				"reason":    "subagent process exited non-zero; completion not accepted",
			}, nil
		}
		if out == "" {
			return map[string]any{
				"completed": false,
				"exitCode":  0,
				"reason":    "subagent produced no output; completion not accepted",
			}, nil
		}
		return map[string]any{"completed": true, "exitCode": 0, "output": out}, nil
	})
}
