// Package eval is the Dev Pack eval harness of Bab 9.4: a set of
// self-contained scenarios that exercise agentkit end-to-end
// against a scripted stub model — no live provider, no
// credentials. Run them with:
//
//	go run ./cmd/eval
//
// Each scenario builds its own temporary agentkit root, so the
// harness never touches a real ~/.agents.
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
)

// Result is one scenario outcome.
type Result struct {
	Name   string
	Status string // PASS | FAIL | SKIP
	Detail string
}

// Scenario is one eval case.
type Scenario struct {
	Name string
	Run  func(ctx context.Context, env *Env) Result
}

// Env carries shared fixtures for scenarios.
type Env struct {
	// EchoMCPBinary is the path of the built testdata/echomcp
	// binary; empty when it could not be built (MCP scenario
	// reports SKIP).
	EchoMCPBinary string
}

// All returns the built-in scenario suite.
func All() []Scenario {
	return []Scenario{
		{"scope-isolation", scenarioIsolation},
		{"skill-from-conversation", scenarioSkill},
		{"mcp-any-agent", scenarioMCP},
		{"subagent-completion", scenarioSubagent},
		{"autocompact-trigger", scenarioAutocompact},
		{"approval-interrupt", scenarioApproval},
		{"budget-stop", scenarioBudget},
	}
}

// RunAll executes every scenario and returns their results.
func RunAll(ctx context.Context, env *Env) []Result {
	var out []Result
	for _, sc := range All() {
		func() {
			defer func() {
				if r := recover(); r != nil {
					out = append(out, Result{Name: sc.Name, Status: "FAIL", Detail: fmt.Sprintf("panic: %v", r)})
				}
			}()
			res := sc.Run(ctx, env)
			res.Name = sc.Name
			out = append(out, res)
		}()
	}
	return out
}

func pass(detail string) Result { return Result{Status: "PASS", Detail: detail} }
func fail(format string, args ...any) Result {
	return Result{Status: "FAIL", Detail: fmt.Sprintf(format, args...)}
}
func skip(reason string) Result { return Result{Status: "SKIP", Detail: reason} }

// --- fixture root ---

const alphaSOUL = "---\nname: alpha\ndescription: Eval alpha\nmodel: default\n---\nYou are ALPHA. Persona marker: ALPHA_PERSONA.\n"
const betaSOUL = "---\nname: beta\ndescription: Eval beta\nmodel: slow\n---\nYou are BETA. Persona marker: BETA_PERSONA.\n"
const markerSkill = "---\nname: marker-skill\ndescription: Teaches the marker protocol\n---\nSKILL_BODY_MARKER_42: the marker word is QUOKKA.\n"

// buildRoot writes a fresh agentkit root into a temp dir.
// mutate may adjust config.json before the Kit is built.
func buildRoot(env *Env, mutate func(cfg map[string]any)) (string, error) {
	root, err := os.MkdirTemp("", "agentkit-eval-root")
	if err != nil {
		return "", err
	}
	write := func(rel, content string) error {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(content), 0o644)
	}
	if err := write("agents/alpha/SOUL.md", alphaSOUL); err != nil {
		return "", err
	}
	if err := write("agents/beta/SOUL.md", betaSOUL); err != nil {
		return "", err
	}
	if err := write("skills/marker-skill/SKILL.md", markerSkill); err != nil {
		return "", err
	}
	cfg := map[string]any{
		"providers": []any{map[string]any{
			"name": "stub", "baseUrl": "http://127.0.0.1:9",
			"protocol": "chat-completions", "contextWindow": 100000,
		}},
		"roles": map[string]any{
			"default": map[string]any{"provider": "stub", "model": "stub-default"},
			"smol":    map[string]any{"provider": "stub", "model": "stub-smol"},
			"slow":    map[string]any{"provider": "stub", "model": "stub-slow"},
			"plan":    map[string]any{"provider": "stub", "model": "stub-plan"},
			"commit":  map[string]any{"provider": "stub", "model": "stub-commit"},
		},
	}
	if mutate != nil {
		mutate(cfg)
	}
	data, _ := json.Marshal(cfg)
	if err := write("config.json", string(data)); err != nil {
		return "", err
	}
	if env != nil && env.EchoMCPBinary != "" {
		mcp := map[string]any{"mcpServers": map[string]any{
			"echo": map[string]any{"type": "stdio", "command": env.EchoMCPBinary},
		}}
		data, _ := json.Marshal(mcp)
		if err := write("mcp.json", string(data)); err != nil {
			return "", err
		}
	}
	return root, nil
}

func newKit(ctx context.Context, root string, stub *stubModel) (*agentkit.Kit, error) {
	return agentkit.New(ctx, agentkit.Config{
		Root: root,
		LLMFactory: func(ctx context.Context, provider agentkit.Provider, modelName string) (model.LLM, error) {
			return stub, nil
		},
	})
}

func runText(ctx context.Context, kit *agentkit.Kit, agentName string, req agentkit.RunRequest) (string, []agentkit.Event, error) {
	a, ok := kit.Agent(agentName)
	if !ok {
		return "", nil, fmt.Errorf("agent %q not found", agentName)
	}
	var events []agentkit.Event
	var text strings.Builder
	var finalErr error
	for ev, err := range a.Run(ctx, req) {
		events = append(events, ev)
		if ev.Type == agentkit.EventTextContent {
			text.WriteString(ev.Text)
		}
		if err != nil {
			finalErr = err
		}
	}
	return text.String(), events, finalErr
}

// --- stub model ---

// stubModel is the eval harness's scripted model: trigger phrases
// in the last user message drive tool calls; function responses
// already present in the turn produce the follow-up replies.
type stubModel struct {
	Usage int32
	calls int
}

func (s *stubModel) Name() string { return "eval-stub" }

func (s *stubModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		s.calls++
		usage := s.Usage
		if usage == 0 {
			usage = 10
		}
		resp := &model.LLMResponse{
			TurnComplete:  true,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{TotalTokenCount: usage},
		}
		text, call := decide(req, s.calls)
		if call != nil {
			resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}
		} else {
			resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}}
		}
		yield(resp, nil)
	}
}

func decide(req *model.LLMRequest, seq int) (string, *genai.FunctionCall) {
	var sys strings.Builder
	if req.Config != nil && req.Config.SystemInstruction != nil {
		for _, p := range req.Config.SystemInstruction.Parts {
			sys.WriteString(p.Text)
		}
	}
	// Function responses after the last user text message.
	start := 0
	for i, c := range req.Contents {
		if c.Role != genai.RoleUser {
			continue
		}
		for _, p := range c.Parts {
			if p.Text != "" {
				start = i + 1
			}
		}
	}
	respFor := func(substr string) (string, bool) {
		for _, c := range req.Contents[start:] {
			for _, p := range c.Parts {
				if p.FunctionResponse != nil && strings.Contains(p.FunctionResponse.Name, substr) {
					data, _ := json.Marshal(p.FunctionResponse.Response)
					return string(data), true
				}
			}
		}
		return "", false
	}
	var all strings.Builder
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			all.WriteString(p.Text)
		}
	}
	if strings.Contains(all.String(), "Summarize this conversation history compactly") {
		return "SUMMARY_TEXT condensed history.", nil
	}
	if r, ok := respFor("use_skill"); ok && strings.Contains(r, "QUOKKA") {
		return "SKILL_APPLIED QUOKKA", nil
	}
	if _, ok := respFor("echo_marker"); ok {
		return "MCP_RESULT ECHO_MARKER_7", nil
	}
	if _, ok := respFor("goal_complete"); ok {
		return "SUBAGENT_DONE", nil
	}
	if _, ok := respFor("worker"); ok {
		return "PARENT_GOT_WORKER", nil
	}
	if _, ok := respFor("write"); ok {
		return "WRITE_DONE", nil
	}
	if strings.Contains(sys.String(), "worker subagent") {
		if _, ok := respFor("goal_complete"); !ok {
			return "", &genai.FunctionCall{ID: fmt.Sprintf("eval-call-%d", seq), Name: "goal_complete", Args: map[string]any{"summary": "done"}}
		}
		return "SUBAGENT_DONE", nil
	}
	last := ""
	for i := len(req.Contents) - 1; i >= 0; i-- {
		if req.Contents[i].Role != genai.RoleUser {
			continue
		}
		for _, p := range req.Contents[i].Parts {
			last += p.Text
		}
		if last != "" {
			break
		}
	}
	mk := func(name string, args map[string]any) *genai.FunctionCall {
		return &genai.FunctionCall{ID: fmt.Sprintf("eval-call-%d", seq), Name: name, Args: args}
	}
	switch {
	case strings.Contains(last, "USE_SKILL"):
		return "", mk("use_skill", map[string]any{"name": "marker-skill"})
	case strings.Contains(last, "USE_MCP"):
		for name := range req.Tools {
			if strings.Contains(name, "echo_marker") {
				return "", mk(name, map[string]any{})
			}
		}
		return "NO_MCP_TOOL", nil
	case strings.Contains(last, "CALL_WORKER"):
		return "", mk("worker", map[string]any{"request": "please do the thing"})
	case strings.Contains(last, "WRITE_FILE"):
		return "", mk("write", map[string]any{"path": "note.txt", "content": "hello-agentkit"})
	}
	return "STUB_REPLY", nil
}
