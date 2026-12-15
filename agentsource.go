package agentkit

import (
	"context"
	"errors"
	"fmt"
)

// ErrAgentNotFound is returned (wrapped) when no agent definition
// exists for a scope/id pair, neither in the file-based root nor in
// the host's AgentSource. Check with errors.Is.
var ErrAgentNotFound = errors.New("agentkit: agent not found")

// ToolPolicy restricts which tools one agent may use and which of
// them need human approval before they run (v0.2).
//
// A nil *ToolPolicy on an AgentDef preserves the v0.1 behavior:
// every tool the kit offers (core tools, host ExtraTools, MCP
// directory tools, subagent tools) is available, and approval is
// governed only by config.json approval.requireForTools.
//
// When a policy is present:
//   - Allow nil means "no allowlist restriction" (the policy only
//     adds approval requirements).
//   - Allow empty but non-nil means the agent gets NO tools at all.
//   - Allow with names means only tools whose exact name is listed
//     are offered. MCP tools carry their prefixed name
//     (<server>_<tool>, see ToolNamePrefix).
//   - RequireApproval lists tool names that must pass the HITL
//     confirmation flow before executing, in addition to any
//     config.json requirement. A tool that is not allowed is never
//     offered, so approval never resurrects a filtered tool.
type ToolPolicy struct {
	Allow           []string `json:"allow,omitempty"`
	RequireApproval []string `json:"requireApproval,omitempty"`
}

// Allows reports whether the policy offers the named tool. A nil
// policy, or a nil Allow list, allows everything; an empty non-nil
// Allow list allows nothing.
func (p *ToolPolicy) Allows(toolName string) bool {
	if p == nil || p.Allow == nil {
		return true
	}
	for _, n := range p.Allow {
		if n == toolName {
			return true
		}
	}
	return false
}

// RequiresApproval reports whether the policy requires HITL
// confirmation for the named tool.
func (p *ToolPolicy) RequiresApproval(toolName string) bool {
	if p == nil {
		return false
	}
	for _, n := range p.RequireApproval {
		if n == toolName {
			return true
		}
	}
	return false
}

// AgentSource lets a host supply agent definitions from its own
// storage (typically one row per user-created agent in the host's
// database), alongside the file-based agents under Root/agents
// (v0.2). agentkit owns the semantics; the host owns storage, auth
// and CRUD — the same split as SessionStore.
//
// AgentFor returns the definition of the agent identified by id as
// visible to scope (the host's owner/user scope, the same value
// hosts pass as RunRequest.ScopeID and X-Agentkit-Scope). It must
// return an error wrapping ErrAgentNotFound when no such agent is
// visible to that scope; returning another owner's agent is a host
// bug, and agentkit additionally rejects a definition whose
// OwnerScope is set and differs from scope. Definitions are read
// fresh on every resolution, so host edits take effect on the next
// run without restarting the kit.
//
// IDs must be unique across scopes: sessions are keyed by agent ID,
// so two owners must never share an ID for different agents.
type AgentSource interface {
	AgentFor(ctx context.Context, scope, id string) (*AgentDef, error)
}

// AgentLister is the optional listing half of an AgentSource. When
// the configured source implements it, Kit.AgentsFor merges its
// definitions into the listing. Sources that cannot list simply do
// not implement it.
type AgentLister interface {
	AgentsFor(ctx context.Context, scope string) ([]*AgentDef, error)
}

// AgentFor resolves one agent for a scope: the host AgentSource is
// consulted first when configured, then the file-based agents
// under Root/agents (visible to every scope, as in v0.1). The id
// matches AgentDef.ID for source agents and the folder name for
// file agents.
func (k *Kit) AgentFor(ctx context.Context, scope, id string) (*Agent, error) {
	if k.cfg.AgentSource != nil {
		def, err := k.cfg.AgentSource.AgentFor(ctx, scope, id)
		if err == nil && def != nil {
			if def.OwnerScope != "" && def.OwnerScope != scope {
				return nil, fmt.Errorf("%w: %q is not visible to this scope", ErrAgentNotFound, id)
			}
			return &Agent{kit: k, def: normalizeDef(def, id)}, nil
		}
		if err != nil && !errors.Is(err, ErrAgentNotFound) {
			return nil, fmt.Errorf("agentkit: agent source lookup %q: %w", id, err)
		}
	}
	// File-based agents reload lazily, mirroring Run (Bab 3).
	if err := k.reload(ctx); err != nil {
		return nil, err
	}
	k.mu.Lock()
	def, ok := k.agents[id]
	k.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, id)
	}
	return &Agent{kit: k, def: def}, nil
}

// AgentsFor lists the agents visible to a scope: file-based agents
// plus, when the AgentSource implements AgentLister, the host's
// definitions for that scope. A source definition shadows a file
// agent with the same key.
func (k *Kit) AgentsFor(ctx context.Context, scope string) ([]AgentInfo, error) {
	byKey := map[string]AgentInfo{}
	for _, info := range k.Agents() {
		byKey[info.Name] = info
	}
	if lister, ok := k.cfg.AgentSource.(AgentLister); ok {
		defs, err := lister.AgentsFor(ctx, scope)
		if err != nil {
			return nil, fmt.Errorf("agentkit: agent source list: %w", err)
		}
		for _, def := range defs {
			if def == nil {
				continue
			}
			if def.OwnerScope != "" && def.OwnerScope != scope {
				continue
			}
			d := normalizeDef(def, def.Key())
			byKey[d.Key()] = AgentInfo{
				ID: d.ID, Name: d.Name, Description: d.Description,
				ModelRole: d.ModelRole, Model: d.Model, OwnerScope: d.OwnerScope,
			}
		}
	}
	infos := make([]AgentInfo, 0, len(byKey))
	for _, info := range byKey {
		infos = append(infos, info)
	}
	sortAgentInfos(infos)
	return infos, nil
}

// normalizeDef fills the identity fields a host definition may
// leave implicit: ID defaults to the lookup id, Name to the ID,
// ModelRole to "default". The host's struct is copied, never
// mutated.
func normalizeDef(def *AgentDef, id string) *AgentDef {
	d := *def
	if d.ID == "" {
		d.ID = id
	}
	if d.Name == "" {
		d.Name = d.ID
	}
	if d.ModelRole == "" {
		d.ModelRole = "default"
	}
	return &d
}
