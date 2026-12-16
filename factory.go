package agentkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit/codingpack"
	"github.com/choirulanwar/agentkit/kittools"
	"github.com/choirulanwar/agentkit/memorypack"
)

// workspaceStateKey is the session-state key a headless Run uses to
// pin a thread's workspace (RunRequest.Workspace).
const workspaceStateKey = "agentkit:workspace"

// sessionTriple extracts the Bab 5 session key (agent, scopeHash,
// threadID) and the readable session state from any ADK context
// flavor: callback/tool contexts expose it directly
// (agent.ReadonlyContext), model calls carry an invocation
// context. ok is false when neither is available.
func sessionTriple(ctx context.Context) (appName, scopeHash, threadID string, state session.ReadonlyState, ok bool) {
	if rc, isRC := ctx.(agent.ReadonlyContext); isRC && rc.SessionID() != "" {
		return rc.AppName(), rc.UserID(), rc.SessionID(), rc.ReadonlyState(), true
	}
	if ic, isIC := ctx.(agent.InvocationContext); isIC && ic.Session() != nil {
		s := ic.Session()
		return s.AppName(), s.UserID(), s.ID(), s.State(), true
	}
	return "", "", "", nil, false
}

// workspaceFor resolves the run workspace from the invocation
// context: the pinned workspace when the session carries one, else
// the per-scope default Root/workspaces/<scopeHash> (Bab 4).
func (k *Kit) workspaceFor(ctx context.Context) (string, error) {
	if _, scopeHash, _, state, ok := sessionTriple(ctx); ok {
		if state != nil {
			if v, err := state.Get(workspaceStateKey); err == nil {
				if s, isStr := v.(string); isStr && s != "" {
					if err := os.MkdirAll(s, 0o755); err != nil {
						return "", err
					}
					return s, nil
				}
			}
		}
		dir := filepath.Join(k.root, "workspaces", scopeHash)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		return dir, nil
	}
	dir := filepath.Join(k.root, "workspaces", "_default")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// supervisorFor resolves the bash supervisor of the live run.
func (k *Kit) supervisorFor(ctx context.Context) *kittools.Supervisor {
	if rs := k.runStateFor(ctx); rs != nil {
		return rs.supervisor
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fallbackSup == nil {
		k.fallbackSup = kittools.NewSupervisor()
	}
	return k.fallbackSup
}

// staticToolset is a tool.Toolset over a fixed tool list.
type staticToolset struct {
	name  string
	tools []tool.Tool
}

func (s staticToolset) Name() string { return s.name }
func (s staticToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	return s.tools, nil
}

// filteredToolset wraps a toolset (MCP) and offers only the tools
// a ToolPolicy allows (v0.2). Filtering happens at Tools() time, so
// a disallowed tool is never declared to the model.
type filteredToolset struct {
	inner  tool.Toolset
	policy *ToolPolicy
}

func (f filteredToolset) Name() string { return f.inner.Name() }
func (f filteredToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	tools, err := f.inner.Tools(ctx)
	if err != nil {
		return nil, err
	}
	return filterByPolicy(f.policy, tools), nil
}

// filterByPolicy keeps only the tools the policy allows. A nil
// policy (or nil Allow) keeps everything, as in v0.1.
func filterByPolicy(policy *ToolPolicy, tools []tool.Tool) []tool.Tool {
	if policy == nil || policy.Allow == nil {
		return tools
	}
	out := make([]tool.Tool, 0, len(tools))
	for _, t := range tools {
		if policy.Allows(t.Name()) {
			out = append(out, t)
		}
	}
	return out
}

// approvalProviderFor builds the HITL confirmation predicate for
// one agent: config.json approval.requireForTools (v0.1) union the
// agent's own ToolPolicy.RequireApproval (v0.2).
func (k *Kit) approvalProviderFor(policy *ToolPolicy) func(name string, args any) bool {
	return func(name string, args any) bool {
		return k.fcfg.Approval.RequiresApproval(name) || policy.RequiresApproval(name)
	}
}

// defFingerprint hashes everything about a definition that changes
// the assembled agent, so host-supplied definitions (fresh struct
// per resolution) reuse the assembly cache until they actually
// change, and an edit rebuilds on the next run.
func defFingerprint(def *AgentDef) string {
	h := sha256.New()
	for _, part := range []string{def.Key(), def.OwnerScope, def.Name, def.Description, def.ModelRole, def.Model, def.Body} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	if def.ToolPolicy != nil {
		h.Write([]byte{1})
		if def.ToolPolicy.Allow == nil {
			h.Write([]byte("allow:*"))
		} else {
			allow := append([]string(nil), def.ToolPolicy.Allow...)
			sort.Strings(allow)
			h.Write([]byte("allow:" + strings.Join(allow, ",")))
		}
		h.Write([]byte{0})
		req := append([]string(nil), def.ToolPolicy.RequireApproval...)
		sort.Strings(req)
		h.Write([]byte("approve:" + strings.Join(req, ",")))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// agentRuntimeName is the ADK agent name for a definition: the
// file-agent name as-is (v0.1), or a sanitized form of the host ID
// (IDs may contain characters ADK agent names reject).
func agentRuntimeName(def *AgentDef) string {
	if def.ID == "" {
		return def.Name
	}
	var b strings.Builder
	b.WriteString("agent_")
	for _, r := range def.ID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// assembledAgent is one built llmagent plus build metadata.
type assembledAgent struct {
	def         *AgentDef
	agent       agent.Agent
	instruction string
	toolNames   []string
	mcpStatuses []MCPStatus
}

// assemble returns the (cached) built agent for a definition,
// rebuilding when the root's content version changed (Bab 6).
func (k *Kit) assemble(ctx context.Context, def *AgentDef) (*assembledAgent, error) {
	if err := k.reload(ctx); err != nil {
		return nil, err
	}
	cacheKey := def.Key() + "\x00" + defFingerprint(def)
	k.mu.Lock()
	if a, ok := k.assembled[cacheKey]; ok {
		k.mu.Unlock()
		return a, nil
	}
	skills := append([]Skill(nil), k.skills...)
	subs := append([]SubagentDef(nil), k.subagents...)
	k.mu.Unlock()

	built, err := k.buildAgent(ctx, def, skills, subs)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	k.assembled[cacheKey] = built
	k.mu.Unlock()
	return built, nil
}

// buildInstruction assembles the system prompt in the fixed order
// of Bab 6.1.
func (k *Kit) buildInstruction(def *AgentDef, skills []Skill) string {
	var b strings.Builder
	b.WriteString(def.Body)
	if cat := SkillCatalog(skills); cat != "" && def.ToolPolicy.Allows("use_skill") {
		b.WriteString("\n\n")
		b.WriteString(cat)
	}
	b.WriteString("\n\nWorkspace: your file tools and bash are rooted at the run workspace for this scope; paths are relative to it and cannot escape it.")
	if k.cfg.ExtraInstruction != "" {
		b.WriteString("\n\n")
		b.WriteString(k.cfg.ExtraInstruction)
	}
	return b.String()
}

// coreTools builds the loose built-in tools shared by root agents
// and (filtered) subagents. def scopes the memory tools to the
// agent+owner (v0.2); nil def = shared memory.
func (k *Kit) coreTools(def *AgentDef, skills []Skill) ([]tool.Tool, error) {
	var tools []tool.Tool
	fileTools, err := kittools.FileTools(k.workspaceFor)
	if err != nil {
		return nil, err
	}
	tools = append(tools, fileTools...)
	bash, err := kittools.BashToolDynamic(k.supervisorFor, k.workspaceFor)
	if err != nil {
		return nil, err
	}
	tools = append(tools, bash)
	useSkill, err := k.useSkillTool(skills)
	if err != nil {
		return nil, err
	}
	tools = append(tools, useSkill)
	planTools, err := kittools.PlanTools()
	if err != nil {
		return nil, err
	}
	tools = append(tools, planTools...)
	goal, err := kittools.GoalCompleteTool()
	if err != nil {
		return nil, err
	}
	tools = append(tools, goal)
	if k.MemoryPackEnabled() {
		scope := memorypack.Scope{}
		if def != nil {
			scope = memorypack.Scope{OwnerScope: def.OwnerScope, AgentID: def.Key()}
		}
		memTools, err := memorypack.ToolsFor(k.memoryStore(), scope)
		if err != nil {
			return nil, err
		}
		tools = append(tools, memTools...)
	}
	if k.CodingPackEnabled() {
		gitTools, err := codingpack.GitTools(k.workspaceFor, k.commitMessage)
		if err != nil {
			return nil, err
		}
		tools = append(tools, gitTools...)
		lspTools, err := codingpack.LSPTools(k.workspaceFor, k.lspManager())
		if err != nil {
			return nil, err
		}
		tools = append(tools, lspTools...)
	}
	return tools, nil
}

// memoryStore returns the host's Config.MemoryStore when set
// (v0.2), else lazily opens the memory pack's file store.
func (k *Kit) memoryStore() memorypack.Memory {
	if k.cfg.MemoryStore != nil {
		return k.cfg.MemoryStore
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.memStore == nil {
		k.memStore = memorypack.NewFileStore(filepath.Join(k.root, "memory"))
	}
	return k.memStore
}

// lspManager lazily creates the coding pack's LSP manager.
func (k *Kit) lspManager() *codingpack.LSPManager {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.lspMgr == nil {
		k.lspMgr = codingpack.NewLSPManager(nil)
	}
	return k.lspMgr
}

// commitMessage generates a conventional commit message with the
// commit role (Bab 9.2).
func (k *Kit) commitMessage(ctx context.Context, diff string) (string, error) {
	resolved, err := k.resolveRole(ctx, "commit")
	if err != nil {
		return "", err
	}
	if resolved.LLM == nil {
		return "", fmt.Errorf("no commit-role model configured")
	}
	req := &model.LLMRequest{
		Model: resolved.ModelName,
		Contents: []*genai.Content{{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{{Text: "Write a single conventional-commit message (type(scope): subject) for this diff. Output only the message.\n\n" + diff}},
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
	msg := strings.TrimSpace(out.String())
	if msg == "" {
		return "", fmt.Errorf("empty commit message")
	}
	return msg, nil
}

// buildAgent assembles one root agent.
func (k *Kit) buildAgent(ctx context.Context, def *AgentDef, skills []Skill, subs []SubagentDef) (*assembledAgent, error) {
	core, err := k.coreTools(def, skills)
	if err != nil {
		return nil, err
	}
	// ToolPolicy (v0.2): core tools and host ExtraTools are
	// filtered before assembly; a disallowed tool is never
	// declared to the model. The filtered core is also what
	// subagents inherit, so a subagent cannot reach a tool its
	// parent agent is denied.
	core = filterByPolicy(def.ToolPolicy, core)
	confirmProvider := k.approvalProviderFor(def.ToolPolicy)

	// Deferred catalog (v0.2.4): when the host supplies
	// DeferredTools, the catalog sits behind search_tools /
	// describe_tool in its own toolset (resolved per model step,
	// so loaded tools appear on the next step), wrapped in the
	// same confirmation gate as every other tool source. ExtraTools
	// outside the catalog stay always-loaded. Without
	// DeferredTools this is exactly the v0.2.3 assembly.
	var loose []tool.Tool
	var toolsets []tool.Toolset
	var deferredNames []string
	if len(k.cfg.DeferredTools) > 0 {
		builtinNames := make([]string, 0, len(core))
		for _, t := range core {
			builtinNames = append(builtinNames, t.Name())
		}
		cat, alwaysExtra, err := k.buildDeferredCatalog(def, builtinNames)
		if err != nil {
			return nil, err
		}
		loose = append(append([]tool.Tool{}, core...), alwaysExtra...)
		toolsets = []tool.Toolset{
			tool.WithConfirmation(staticToolset{name: "agentkit-core", tools: loose}, false, confirmProvider),
			tool.WithConfirmation(deferredToolset{cat: cat}, false, confirmProvider),
		}
		deferredNames = cat.alwaysLoadedNames()
	} else {
		loose = append(append([]tool.Tool{}, core...), filterByPolicy(def.ToolPolicy, k.cfg.ExtraTools)...)
		toolsets = []tool.Toolset{
			tool.WithConfirmation(staticToolset{name: "agentkit-core", tools: loose}, false, confirmProvider),
		}
	}

	// MCP: global directory, offered to every agent (Bab 6.3).
	mcpToolsets, statuses := k.mcp.buildMCPToolsets(ctx)
	for _, st := range statuses {
		if st.Err != nil {
			k.logger.Warn("agentkit: MCP server skipped", "server", st.Name, "err", st.Err)
		} else {
			k.logger.Info("agentkit: MCP server connected", "server", st.Name, "tools", st.ToolCount)
		}
	}
	filteredMCP := make([]tool.Toolset, 0, len(mcpToolsets))
	for _, ts := range mcpToolsets {
		if def.ToolPolicy != nil && def.ToolPolicy.Allow != nil {
			ts = filteredToolset{inner: ts, policy: def.ToolPolicy}
		}
		filteredMCP = append(filteredMCP, ts)
		toolsets = append(toolsets, tool.WithConfirmation(ts, false, confirmProvider))
	}

	// Subagents as tools (Bab 8.4).
	subTools, err := k.subagentTools(ctx, def, skills, core, filteredMCP)
	subTools = filterByPolicy(def.ToolPolicy, subTools)
	if err != nil {
		return nil, err
	}
	if len(subTools) > 0 {
		toolsets = append(toolsets, tool.WithConfirmation(staticToolset{name: "agentkit-subagents", tools: subTools}, false, confirmProvider))
	}

	instruction := k.buildInstruction(def, skills)
	a, err := llmagent.New(llmagent.Config{
		Name:                 agentRuntimeName(def),
		Description:          def.Description,
		Model:                &resolvingModel{kit: k, role: def.ModelRole, fixedModel: def.Model, main: true},
		Instruction:          instruction,
		Toolsets:             toolsets,
		BeforeAgentCallbacks: k.beforeTurnCallbacks(),
		AfterAgentCallbacks:  k.afterTurnCallbacks(),
		BeforeModelCallbacks: k.beforeModelCallbacks(),
		AfterModelCallbacks:  k.afterModelCallbacks(),
		BeforeToolCallbacks:  k.beforeToolCallbacks(),
		AfterToolCallbacks:   k.afterToolCallbacks(),
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(loose)+len(deferredNames)+len(subTools))
	for _, t := range loose {
		names = append(names, t.Name())
	}
	// Deferred catalog: only the initially offered names (meta +
	// core); the rest of the catalog loads per session on search.
	names = append(names, deferredNames...)
	for _, t := range subTools {
		names = append(names, t.Name())
	}
	for _, st := range statuses {
		for _, tn := range st.Tools {
			full := ToolNamePrefix(st.Name) + "_" + tn
			if def.ToolPolicy.Allows(full) {
				names = append(names, full)
			}
		}
	}
	return &assembledAgent{def: def, agent: a, instruction: instruction, toolNames: names, mcpStatuses: statuses}, nil
}

// --- callbacks composition (Bab 8.6, 8.7, 6.5 compactor) ---

func (k *Kit) beforeTurnCallbacks() []agent.BeforeAgentCallback {
	var cbs []agent.BeforeAgentCallback
	cbs = append(cbs, func(ctx agent.Context) (*genai.Content, error) {
		// Handler path: create the run bookkeeping lazily.
		if appName, scopeHash, threadID, _, ok := sessionTriple(ctx); ok {
			if k.runs.get(appName, scopeHash, threadID) == nil {
				rs := k.runs.begin(appName, scopeHash, threadID, "")
				rs.ephemeral = true
				if us, ok := k.store.(SessionUsageStore); ok {
					if total, err := us.SessionUsage(ctx, appName, scopeHash, threadID); err == nil {
						rs.sessionBase = total
					}
				}
			}
		}
		if k.hooks.has("beforeTurn") {
			k.hooks.run(ctx, "beforeTurn", map[string]any{"agent": ctx.AgentName()})
		}
		return nil, nil
	})
	if k.cfg.Callbacks.BeforeTurn != nil {
		cbs = append(cbs, k.cfg.Callbacks.BeforeTurn)
	}
	return cbs
}

func (k *Kit) afterTurnCallbacks() []agent.AfterAgentCallback {
	var cbs []agent.AfterAgentCallback
	if k.cfg.Callbacks.AfterTurn != nil {
		cbs = append(cbs, k.cfg.Callbacks.AfterTurn)
	}
	cbs = append(cbs, func(ctx agent.Context) (*genai.Content, error) {
		if k.hooks.has("afterTurn") {
			k.hooks.run(ctx, "afterTurn", map[string]any{"agent": ctx.AgentName()})
		}
		if appName, scopeHash, threadID, _, ok := sessionTriple(ctx); ok {
			if rs := k.runs.get(appName, scopeHash, threadID); rs != nil {
				// Persist session usage for the per-session budget.
				if us, ok := k.store.(SessionUsageStore); ok {
					_, total, _ := rs.totals()
					_ = us.RecordSessionUsage(ctx, appName, scopeHash, threadID, rs.sessionBase+total)
				}
				if rs.ephemeral {
					k.runs.end(appName, scopeHash, threadID)
				}
			}
		}
		return nil, nil
	})
	return cbs
}

func (k *Kit) beforeModelCallbacks() []llmagent.BeforeModelCallback {
	var cbs []llmagent.BeforeModelCallback
	if k.cfg.Callbacks.BeforeModel != nil {
		cbs = append(cbs, k.cfg.Callbacks.BeforeModel)
	}
	return cbs
}

func (k *Kit) afterModelCallbacks() []llmagent.AfterModelCallback {
	var cbs []llmagent.AfterModelCallback
	if k.cfg.Callbacks.AfterModel != nil {
		cbs = append(cbs, k.cfg.Callbacks.AfterModel)
	}
	return cbs
}

// bashDenied checks a bash command against the static deny policy
// of Bab 8.7. Patterns are regexes when they compile, substrings
// otherwise.
func (k *Kit) bashDenied(command string) (string, bool) {
	for _, pat := range k.fcfg.Approval.DenyBashPatterns {
		if re, err := regexp.Compile(pat); err == nil {
			if re.MatchString(command) {
				return pat, true
			}
		} else if strings.Contains(command, pat) {
			return pat, true
		}
	}
	return "", false
}

func (k *Kit) beforeToolCallbacks() []llmagent.BeforeToolCallback {
	var cbs []llmagent.BeforeToolCallback
	// agentkit policy first: shell-hook veto + bash deny patterns.
	cbs = append(cbs, func(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
		if rs := k.runStateFor(ctx); rs != nil {
			rs.addTool(t.Name())
		}
		if t.Name() == "bash" {
			if cmd, _ := args["command"].(string); cmd != "" {
				if pat, denied := k.bashDenied(cmd); denied {
					return map[string]any{"error": fmt.Sprintf("denied by agentkit bash policy (pattern %q)", pat)}, nil
				}
			}
		}
		if k.hooks.has("beforeTool") {
			if veto, msg := k.hooks.run(ctx, "beforeTool", map[string]any{"tool": t.Name(), "args": args}); veto {
				return map[string]any{"error": msg}, nil
			}
		}
		return nil, nil
	})
	if k.cfg.Callbacks.BeforeTool != nil {
		cbs = append(cbs, k.cfg.Callbacks.BeforeTool)
	}
	return cbs
}

func (k *Kit) afterToolCallbacks() []llmagent.AfterToolCallback {
	var cbs []llmagent.AfterToolCallback
	if k.cfg.Callbacks.AfterTool != nil {
		cbs = append(cbs, k.cfg.Callbacks.AfterTool)
	}
	cbs = append(cbs, func(ctx agent.Context, t tool.Tool, args, result map[string]any, err error) (map[string]any, error) {
		if k.hooks.has("afterTool") {
			k.hooks.run(ctx, "afterTool", map[string]any{"tool": t.Name()})
		}
		// Subagent completion notification (Bab 8.6).
		if err == nil && k.isSubagentName(t.Name()) {
			if rs := k.runStateFor(ctx); rs != nil {
				k.emit(Event{Type: EventSubagentCompleted, ThreadID: rs.threadID, ToolName: t.Name()})
			}
		}
		// Coding pack: format-on-edit (Bab 9.2).
		if err == nil && k.CodingPackEnabled() && (t.Name() == "write" || t.Name() == "edit") {
			if p, _ := args["path"].(string); p != "" {
				if ws, werr := k.workspaceFor(ctx); werr == nil {
					if ferr := k.lspManager().Format(ctx, ws, p); ferr != nil {
						k.logger.Debug("agentkit: format-on-edit skipped", "path", p, "err", ferr)
					}
				}
			}
		}
		// Every tool output passes the compactor (Bab 6.5).
		if result != nil {
			result = kittools.Compact(t.Name(), result)
		}
		return result, nil
	})
	return cbs
}

func (k *Kit) isSubagentName(name string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, d := range k.subagents {
		if d.Name == name {
			return true
		}
	}
	return false
}

// emit delivers an event to Config.OnEvent (nil-safe).
func (k *Kit) emit(ev Event) {
	if k.cfg.OnEvent != nil {
		k.cfg.OnEvent(ev)
	}
}
