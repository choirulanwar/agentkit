package agentkit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
)

// AgentDef is one agent definition loaded from agents/<name>/SOUL.md
// (Bab 3.2). The body of SOUL.md is the agent's core system prompt.
type AgentDef struct {
	Name        string
	Description string
	// ModelRole is the model role named by the SOUL frontmatter
	// ("model:"), defaulting to "default" (Bab 6.4).
	ModelRole string
	Body      string
	Dir       string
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
