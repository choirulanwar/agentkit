package agentkit

import (
	"fmt"
	"strings"
)

// parseFrontmatter splits a markdown document into its YAML-ish
// frontmatter (flat "key: value" lines between --- fences) and body.
// It intentionally supports only the flat scalar fields the contract
// uses (name, description, model, role, tools, timeoutSeconds, mode,
// worktree, command) — no nested YAML.
func parseFrontmatter(doc string) (map[string]string, string, error) {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	if !strings.HasPrefix(doc, "---\n") {
		return map[string]string{}, doc, nil
	}
	rest := doc[len("---\n"):]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, "", fmt.Errorf("frontmatter fence not closed")
	}
	head := rest[:end]
	body := rest[end+len("\n---"):]
	body = strings.TrimPrefix(body, "\n")
	fields := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, "", fmt.Errorf("frontmatter line %q is not key: value", line)
		}
		v = strings.TrimSpace(v)
		v = strings.Trim(v, `"'`)
		fields[strings.TrimSpace(k)] = v
	}
	return fields, body, nil
}

// splitList parses a comma-separated frontmatter list value.
func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
