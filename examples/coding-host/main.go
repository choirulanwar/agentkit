// Command coding-host is the coding host of Bab 10(b): it enables
// the coding pack (git tools, LSP tools, process+worktree
// subagents) and drives one headless run against a workspace,
// printing the AG-UI event stream.
//
// Usage:
//
//	go run ./examples/coding-host -root ~/.agents -agent dev \
//	    -workspace /path/to/repo -message "show me the diff"
//
// Set AGENTKIT_DEMO_STUB=1 to run against a built-in stub model
// (no provider needed): the stub asks for git_diff when the
// message says GIT_DIFF and otherwise replies with a fixed line.
// That mode exists for smoke tests and demos.
package main

import (
	"context"
	"flag"
	"fmt"
	"iter"
	"log"
	"os"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
)

// stubModel is a minimal scripted model.LLM for the demo mode.
type stubModel struct{ calls int }

func (s *stubModel) Name() string { return "demo-stub" }

func (s *stubModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		s.calls++
		resp := &model.LLMResponse{TurnComplete: true}
		text := "DEMO_STUB_REPLY"
		var call *genai.FunctionCall
		var last strings.Builder
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				last.WriteString(p.Text)
				if p.FunctionResponse != nil && strings.Contains(p.FunctionResponse.Name, "git_diff") {
					text = "DEMO_DIFF_SEEN"
				}
			}
		}
		if strings.Contains(last.String(), "GIT_DIFF") && s.calls == 1 {
			call = &genai.FunctionCall{ID: "demo-1", Name: "git_diff", Args: map[string]any{}}
		}
		if call != nil {
			resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}
		} else {
			resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}}
		}
		yield(resp, nil)
	}
}

func main() {
	root := flag.String("root", "", "agentkit root (default ~/.agents)")
	agentName := flag.String("agent", "", "agent name (default: first agent in root)")
	workspace := flag.String("workspace", "", "workspace dir (default: per-scope workspace)")
	message := flag.String("message", "GIT_DIFF please", "user message for the run")
	flag.Parse()

	on := true
	cfg := agentkit.Config{Root: *root, CodingPack: &on}
	if os.Getenv("AGENTKIT_DEMO_STUB") == "1" {
		stub := &stubModel{}
		cfg.LLMFactory = func(ctx context.Context, provider agentkit.Provider, modelName string) (model.LLM, error) {
			return stub, nil
		}
	}
	kit, err := agentkit.New(context.Background(), cfg)
	if err != nil {
		log.Fatalf("agentkit.New: %v", err)
	}
	defer kit.Close()

	name := *agentName
	if name == "" {
		agents := kit.Agents()
		if len(agents) == 0 {
			log.Fatalf("no agents in root %q", *root)
		}
		name = agents[0].Name
	}
	agent, ok := kit.Agent(name)
	if !ok {
		log.Fatalf("agent %q not found", name)
	}
	for ev, err := range agent.Run(context.Background(), agentkit.RunRequest{
		ScopeID:   "demo",
		ThreadID:  "demo-thread",
		Workspace: *workspace,
		Message:   *message,
	}) {
		if err != nil {
			log.Fatalf("run error: %v", err)
		}
		fmt.Printf("%s %s%s\n", ev.Type, ev.ToolName, ev.Text)
	}
}
