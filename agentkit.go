// Package agentkit is an embeddable AI-agent module for Go hosts.
//
// agentkit is a library, not an application: it has no database, no
// webserver of its own and no UI. A host constructs one Kit bound to a
// file-based root directory (default ~/.agents), mounts Kit.Handler()
// (AG-UI over HTTP/SSE) on its own webserver, and/or drives agents
// headlessly through Agent.Run. The v0.1 contract was frozen
// 2026-12-02; v0.2 (2026-12-16) adds host-supplied per-owner
// agents (AgentSource), per-agent ToolPolicy, and the team/ and
// schedule/ packages, all additively; v0.2.4 adds the deferred
// tool catalog (Config.DeferredTools, search_tools/describe_tool
// progressive disclosure); v0.2.5 adds inbound MCP prompt
// discovery (MCPDirectory.Prompts/GetPrompt). See README.md.
package agentkit

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"

	"github.com/choirulanwar/agentkit/codingpack"
	"github.com/choirulanwar/agentkit/kittools"
	"github.com/choirulanwar/agentkit/memorypack"
)

// Version is the agentkit module version (semver, Bab 11).
const Version = "0.2.5"

// Config configures one Kit. The zero value is usable: Root defaults
// to ~/.agents and the session store defaults to JSONL files under
// that root.
type Config struct {
	// Root is the agentkit root directory (Bab 3). Default "~/.agents".
	Root string
	// CodingPack forces the coding pack on/off, overriding config.json.
	CodingPack *bool
	// MemoryPack forces the memory pack on/off, overriding config.json.
	MemoryPack *bool
	// ExtraTools are host-provided function tools, offered to every
	// agent as-is (Bab 6.5).
	ExtraTools []tool.Tool
	// DeferredTools is the host's full tool catalog beyond the
	// always-loaded core (v0.2.4). When non-empty, catalog tools
	// are not declared to the model up front; the agent gets the
	// search_tools/describe_tool meta tools plus DeferredCore
	// tools, and catalog tools load into the session on search or
	// describe (progressive disclosure). ExtraTools keep their
	// always-loaded behavior unless their name also appears here.
	// Nil/empty = v0.2.3 behavior, no meta tools. See deferred.go
	// for the full semantics; appending DeferredToolsGuidance to
	// ExtraInstruction is recommended.
	DeferredTools []tool.Tool
	// DeferredCore names tools (from ExtraTools and/or
	// DeferredTools) that stay always-loaded when the deferred
	// catalog is enabled — the small set every turn needs. May be
	// empty. Ignored when DeferredTools is empty. Names blocked
	// by an agent's ToolPolicy are not loaded.
	DeferredCore []string
	// ExtraInstruction is appended last to every agent's instruction
	// (Bab 6.1 step 4).
	ExtraInstruction string
	// Callbacks are the host's before/after hooks (Bab 8.6).
	Callbacks Callbacks
	// OnEvent, when set, receives every event a run emits plus
	// agentkit notifications (run summary, approval requests,
	// subagent completion). It is called synchronously; keep it fast.
	OnEvent func(Event)
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// SessionStore replaces the default JSONL session store
	// (Bab 5). It must be safe for concurrent use.
	SessionStore SessionStore
	// LLMFactory, when set, replaces the built-in provider resolver
	// (Bab 6.4). It exists so hosts with their own model plumbing —
	// and tests/evals with stub models — can supply model.LLM
	// instances per provider+model pair.
	LLMFactory func(ctx context.Context, provider Provider, modelName string) (model.LLM, error)
	// MaxConcurrentSubagents bounds the subagent pool (Bab 8.4).
	// Default 4.
	MaxConcurrentSubagents int
	// ExternalSpawner enables mode=acp subagents (Bab 8.4,
	// optional). Nil = StubSpawner: ACP calls fail with a clear
	// not-implemented error.
	ExternalSpawner ExternalSpawner
	// AgentSource supplies host-owned agent definitions per scope
	// (v0.2), alongside the file-based agents under Root/agents.
	// Nil = file-based only (v0.1 behavior).
	AgentSource AgentSource
	// MemoryStore replaces the memory pack's file store with a
	// host-backed store (v0.2), so entries can live in the host's
	// database scoped per agent+owner. Setting it enables the
	// memory tools unless MemoryPack is explicitly false. Nil =
	// the bundled FileStore under Root/memory.
	MemoryStore memorypack.Memory
}

// Kit is one agentkit installation bound to one root directory.
type Kit struct {
	cfg    Config
	root   string
	logger *slog.Logger
	fcfg   *FileConfig
	store  SessionStore

	mu        sync.Mutex
	agents    map[string]*AgentDef
	skills    []Skill
	mcp       *MCPDirectory
	subagents []SubagentDef
	version   string // content hash of the root's build inputs
	assembled map[string]*assembledAgent
	runs      *runRegistry
	hooks     *hookRunner
	closed    bool

	fallbackSup *kittools.Supervisor
	subSem      chan struct{}
	lspMgr      *codingpack.LSPManager
	memStore    memorypack.Memory
}

// AgentInfo describes one agent: file-based under Root/agents, or
// host-supplied through an AgentSource (then ID and OwnerScope are
// set, v0.2).
type AgentInfo struct {
	ID          string `json:"id,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	ModelRole   string `json:"modelRole"`
	Model       string `json:"model,omitempty"`
	OwnerScope  string `json:"ownerScope,omitempty"`
}

// Agent is a handle to one named agent of a Kit.
type Agent struct {
	kit *Kit
	def *AgentDef
}

// Def returns the definition this handle was resolved from. Treat
// it as read-only.
func (a *Agent) Def() *AgentDef { return a.def }

// New constructs a Kit. It performs no network calls (Bab 4): MCP
// connections open lazily on the first run that needs them.
func New(ctx context.Context, cfg Config) (*Kit, error) {
	root := cfg.Root
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("agentkit: resolve home dir: %w", err)
		}
		root = filepath.Join(home, ".agents")
	}
	if strings.HasPrefix(root, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("agentkit: resolve home dir: %w", err)
		}
		root = filepath.Join(home, root[2:])
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("agentkit: root path: %w", err)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	fcfg, err := LoadFileConfig(abs)
	if err != nil {
		return nil, err
	}
	store := cfg.SessionStore
	if store == nil {
		store = NewJSONLSessionStore(abs, logger)
	}
	k := &Kit{
		cfg:       cfg,
		root:      abs,
		logger:    logger,
		fcfg:      fcfg,
		store:     store,
		assembled: map[string]*assembledAgent{},
		runs:      newRunRegistry(),
		hooks:     newHookRunner(fcfg.Hooks, logger),
	}
	if err := k.reload(ctx); err != nil {
		return nil, err
	}
	return k, nil
}

// Root returns the kit's root directory (absolute).
func (k *Kit) Root() string { return k.root }

// FileConfig returns the parsed config.json.
func (k *Kit) FileConfig() *FileConfig { return k.fcfg }

// Store returns the session store in use.
func (k *Kit) Store() SessionStore { return k.store }

// CodingPackEnabled reports whether the coding pack is on.
func (k *Kit) CodingPackEnabled() bool {
	if k.cfg.CodingPack != nil {
		return *k.cfg.CodingPack
	}
	return k.fcfg.CodingPack
}

// MemoryPackEnabled reports whether the memory pack is on.
func (k *Kit) MemoryPackEnabled() bool {
	if k.cfg.MemoryPack != nil {
		return *k.cfg.MemoryPack
	}
	if k.cfg.MemoryStore != nil {
		return true
	}
	return k.fcfg.MemoryPack
}

// reload (re)reads the root's build inputs (agents, skills, MCP
// directory, subagent definitions) and drops cached assemblies when
// the content version changed (Bab 3, Bab 6).
func (k *Kit) reload(ctx context.Context) error {
	agents, err := LoadAgentDefs(k.root, k.logger)
	if err != nil {
		return err
	}
	skills, err := LoadSkills(k.root, k.logger)
	if err != nil {
		return err
	}
	mcpDir, err := LoadMCPDirectory(k.root)
	if err != nil {
		return err
	}
	subs, err := LoadSubagentDefs(k.root, k.logger)
	if err != nil {
		return err
	}
	version := rootContentVersion(k.root)

	k.mu.Lock()
	defer k.mu.Unlock()
	if version != k.version {
		k.assembled = map[string]*assembledAgent{}
		k.version = version
	}
	k.agents = agents
	k.skills = skills
	k.mcp = mcpDir
	k.subagents = subs
	return nil
}

// Agents lists the agents available under Root/agents, by name.
func (k *Kit) Agents() []AgentInfo {
	k.mu.Lock()
	defer k.mu.Unlock()
	infos := make([]AgentInfo, 0, len(k.agents))
	for _, def := range k.agents {
		infos = append(infos, AgentInfo{Name: def.Name, Description: def.Description, ModelRole: def.ModelRole})
	}
	sortAgentInfos(infos)
	return infos
}

// Agent returns the named agent, if it exists.
func (k *Kit) Agent(name string) (*Agent, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	def, ok := k.agents[name]
	if !ok {
		return nil, false
	}
	return &Agent{kit: k, def: def}, true
}

// Skills returns the global skill directory (Bab 6.2).
func (k *Kit) Skills() []Skill {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]Skill(nil), k.skills...)
}

// MCPDirectory returns the global MCP directory as of the last
// reload (Bab 3.3), e.g. to list or expand server prompts via
// MCPDirectory.Prompts/GetPrompt (v0.2.5). The directory is a
// snapshot: reload replaces it wholesale and never mutates it, so
// the returned value is safe to keep and use concurrently. A host
// that needs mcp.json edits picked up outside a run should call
// LoadMCPDirectory on the root itself.
func (k *Kit) MCPDirectory() *MCPDirectory {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.mcp
}

// Close releases resources held by the Kit: it kills any bash
// processes still registered by runs and closes MCP connections.
func (k *Kit) Close() error {
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return nil
	}
	k.closed = true
	k.mu.Unlock()
	k.runs.killAll()
	return nil
}
