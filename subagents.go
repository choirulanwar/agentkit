package agentkit

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Subagent modes (Bab 8.4).
const (
	SubagentModeInProcess = "in-process"
	SubagentModeProcess   = "process"
	SubagentModeACP       = "acp"
)

// SubagentDef is one subagent definition (Bab 3.4): a markdown file
// with frontmatter, or one of the built-in types.
type SubagentDef struct {
	Name           string
	Description    string
	Role           string   // model role; default "default"
	Tools          []string // tool names, or ["*"] for all
	TimeoutSeconds int
	Mode           string // in-process | process
	Worktree       bool   // process mode only: run in an isolated git worktree
	Command        string // process mode only: command run with the task on stdin
	Body           string // the subagent's instruction
	Builtin        bool
}

// builtinSubagents are the types shipped inside the module
// (Bab 8.4). Files in Root/subagents override them by name.
func builtinSubagents() []SubagentDef {
	mk := func(name, desc, role, body string) SubagentDef {
		return SubagentDef{Name: name, Description: desc, Role: role, Mode: SubagentModeInProcess, Tools: []string{"*"}, Body: body, Builtin: true}
	}
	return []SubagentDef{
		mk("explore", "Read-only exploration of the workspace and available information", "smol",
			"You are an exploration subagent. Investigate the assigned question using read-only tools (read, grep, find, tree) and report concrete findings with file references. Do not modify anything. Finish with goal_complete."),
		mk("plan", "Produces a structured step plan for a task", "plan",
			"You are a planning subagent. Break the assigned task into an ordered, concrete step plan using plan_set, then report the plan. Do not execute the steps. Finish with goal_complete."),
		mk("architect", "Designs structure and interfaces for a change", "slow",
			"You are an architect subagent. Analyze the assigned problem, propose a design (components, interfaces, data flow, risks) and report it. Do not implement. Finish with goal_complete."),
		mk("designer", "Designs user-facing presentation and interaction", "default",
			"You are a designer subagent. Propose the presentation/interaction design for the assigned task and report it concretely. Finish with goal_complete."),
		mk("task", "General-purpose subagent for a bounded task", "default",
			"You are a task subagent. Complete the assigned bounded task with your tools and report exactly what you did and produced. Finish with goal_complete."),
		mk("quick-task", "Fast subagent for small, well-defined tasks", "smol",
			"You are a quick-task subagent. Do the small assigned task directly and report briefly. Finish with goal_complete."),
		mk("worker", "Implements a concrete piece of work end to end", "default",
			"You are a worker subagent. Implement the assigned piece of work completely, verify it with your tools, and report the result. Finish with goal_complete."),
		mk("code-reviewer", "Reviews code changes for correctness and quality", "slow",
			"You are a code-review subagent. Review the assigned changes for bugs, risks and quality issues; report findings ordered by severity with file references. Do not modify code. Finish with goal_complete."),
		mk("spec-reviewer", "Checks work against a specification or contract", "default",
			"You are a spec-review subagent. Compare the assigned work against its specification point by point and report conformance and gaps. Do not modify anything. Finish with goal_complete."),
		mk("memory-compressor", "Compresses long histories into compact summaries", "smol",
			"You are a memory-compressor subagent. Summarize the assigned material into a compact, faithful summary preserving names, decisions and open items. Finish with goal_complete."),
	}
}

// LoadSubagentDefs returns the built-in definitions overridden and
// extended by Root/subagents/*.md files (Bab 3.4).
func LoadSubagentDefs(root string, logger *slog.Logger) ([]SubagentDef, error) {
	byName := map[string]SubagentDef{}
	for _, d := range builtinSubagents() {
		byName[d.Name] = d
	}
	dir := filepath.Join(root, "subagents")
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("agentkit: read subagents dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			logger.Warn("agentkit: subagent def unreadable", "file", e.Name(), "err", err)
			continue
		}
		def, err := ParseSubagentDef(strings.TrimSuffix(e.Name(), ".md"), string(data))
		if err != nil {
			logger.Warn("agentkit: subagent def invalid", "file", e.Name(), "err", err)
			continue
		}
		byName[def.Name] = def
	}
	out := make([]SubagentDef, 0, len(byName))
	for _, d := range byName {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ParseSubagentDef parses one subagent markdown definition.
func ParseSubagentDef(fileBase, doc string) (SubagentDef, error) {
	fields, body, err := parseFrontmatter(doc)
	if err != nil {
		return SubagentDef{}, err
	}
	def := SubagentDef{
		Name:        fields["name"],
		Description: fields["description"],
		Role:        fields["role"],
		Mode:        fields["mode"],
		Command:     fields["command"],
		Body:        body,
	}
	if def.Name == "" {
		def.Name = fileBase
	}
	if def.Role == "" {
		def.Role = "default"
	}
	if def.Mode == "" {
		def.Mode = SubagentModeInProcess
	}
	if def.Mode != SubagentModeInProcess && def.Mode != SubagentModeProcess && def.Mode != SubagentModeACP {
		return SubagentDef{}, fmt.Errorf("invalid mode %q", def.Mode)
	}
	def.Tools = splitList(fields["tools"])
	if len(def.Tools) == 0 {
		def.Tools = []string{"*"}
	}
	if v := fields["timeoutSeconds"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return SubagentDef{}, fmt.Errorf("timeoutSeconds: %w", err)
		}
		def.TimeoutSeconds = n
	}
	def.Worktree = fields["worktree"] == "true"
	return def, nil
}
