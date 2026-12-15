package agentkit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
)

// AgentDef is one agent definition. File-based definitions load
// from agents/<name>/SOUL.md (Bab 3.2), whose body is the agent's
// core system prompt; host definitions come from an AgentSource
// (v0.2) with the same shape. An agent is a plain, generic preset —
// name, instructions, model choice, tool policy — with no workflow
// or domain baked in.
type AgentDef struct {
	// ID is the stable unique identity of a host-supplied agent
	// (v0.2). Empty for file-based agents, whose Name is the
	// identity. Sessions are keyed by Key(), so IDs must be unique
	// across owners.
	ID string
	// OwnerScope is the host scope that owns this agent (v0.2).
	// Empty means shared/file-based, visible to every scope. When
	// set, Kit.AgentFor refuses to resolve the agent for any other
	// scope.
	OwnerScope  string
	Name        string
	Description string
	// ModelRole is the model role named by the SOUL frontmatter
	// ("model:"), defaulting to "default" (Bab 6.4). The role picks
	// the provider; Model below may override the model name on it.
	ModelRole string
	// Model optionally pins a concrete model name on the role's
	// provider (v0.2), replacing the role's configured model. A
	// per-run X-Agentkit-Model override still wins for that run.
	// Empty = the role's configured model (v0.1 behavior).
	Model string
	// ToolPolicy restricts this agent's tools (v0.2). Nil = every
	// tool the kit offers, as in v0.1.
	ToolPolicy *ToolPolicy
	Body       string
	Dir        string
}

// Key is the agent's identity for sessions, assembly caching and
// transport routing: ID when set, else Name.
func (d *AgentDef) Key() string {
	if d.ID != "" {
		return d.ID
	}
	return d.Name
}

// LoadAgentDefs reads every agents/<name>/SOUL.md under root. A
// broken entry is skipped and logged, never fatal (Bab 3).
func LoadAgentDefs(root string, logger *slog.Logger) (map[string]*AgentDef, error) {
	defs := map[string]*AgentDef{}
	agentsDir := filepath.Join(root, "agents")
	entries, err := os.ReadDir(agentsDir)
	if os.IsNotExist(err) {
		return defs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("agentkit: read agents dir: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		dir := filepath.Join(agentsDir, name)
		data, err := os.ReadFile(filepath.Join(dir, "SOUL.md"))
		if err != nil {
			logger.Warn("agentkit: agent skipped, SOUL.md unreadable", "agent", name, "err", err)
			continue
		}
		def, err := ParseSOUL(name, string(data))
		if err != nil {
			logger.Warn("agentkit: agent skipped, SOUL.md invalid", "agent", name, "err", err)
			continue
		}
		def.Dir = dir
		defs[name] = def
	}
	return defs, nil
}

// ParseSOUL parses one SOUL.md document for the agent named dirName.
// The frontmatter name, when present, must match the folder name
// (Bab 3.2).
func ParseSOUL(dirName, doc string) (*AgentDef, error) {
	fields, body, err := parseFrontmatter(doc)
	if err != nil {
		return nil, err
	}
	if n := fields["name"]; n != "" && n != dirName {
		return nil, fmt.Errorf("frontmatter name %q does not match folder %q", n, dirName)
	}
	role := fields["model"]
	if role == "" {
		role = "default"
	}
	return &AgentDef{
		Name:        dirName,
		Description: fields["description"],
		ModelRole:   role,
		Body:        body,
	}, nil
}

func sortAgentInfos(infos []AgentInfo) {
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })
}
