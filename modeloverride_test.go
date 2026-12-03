package agentkit_test

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
)

// echoModel replies with the exact model name the resolved request
// carries, plus the thinking config stamped on it, so a test can
// see which model and reasoning level a run actually used.
type echoModel struct{}

func (echoModel) Name() string { return "echo-model" }

func (echoModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		text := "MODEL_IS " + req.Model
		if req.Config != nil && req.Config.ThinkingConfig != nil {
			tc := req.Config.ThinkingConfig
			switch {
			case tc.ThinkingLevel != "":
				text += " THINKING " + string(tc.ThinkingLevel)
			case tc.ThinkingBudget != nil:
				text += fmt.Sprintf(" THINKING_BUDGET %d", *tc.ThinkingBudget)
			}
		}
		yield(&model.LLMResponse{
			Content:       &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{TotalTokenCount: 5},
			TurnComplete:  true,
		}, nil)
	}
}

// recordingFactory is an LLMFactory that records every model name
// it is asked for and returns the echo model.
type recordingFactory struct {
	mu    sync.Mutex
	names []string
}

func (f *recordingFactory) factory(ctx context.Context, provider agentkit.Provider, modelName string) (model.LLM, error) {
	f.mu.Lock()
	f.names = append(f.names, modelName)
	f.mu.Unlock()
	return echoModel{}, nil
}

func (f *recordingFactory) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.names...)
}

// writeModelRoot creates a minimal agents root with one agent whose
// default role resolves to provider "stub", model "stub-default".
// providerModels, when non-nil, becomes the provider's explicit
// model list in config.json.
func writeModelRoot(t *testing.T, agentName string, providerModels []string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	provider := map[string]any{
		"name": "stub", "baseUrl": "http://127.0.0.1:9", "protocol": "chat-completions", "contextWindow": 100000,
	}
	if providerModels != nil {
		provider["models"] = providerModels
	}
	cfg := map[string]any{
		"providers": []any{provider},
		"roles": map[string]any{
			"default": map[string]any{"provider": "stub", "model": "stub-default"},
			"smol":    map[string]any{"provider": "stub", "model": "stub-smol"},
			"slow":    map[string]any{"provider": "stub", "model": "stub-slow"},
			"plan":    map[string]any{"provider": "stub", "model": "stub-plan"},
			"commit":  map[string]any{"provider": "stub", "model": "stub-commit"},
		},
	}
	data, _ := json.Marshal(cfg)
	if err := os.MkdirAll(filepath.Join(root, "agents", agentName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	soul := fmt.Sprintf("---\nname: %s\ndescription: Model override test agent\nmodel: default\n---\nYou are %s, a test agent.\n", agentName, agentName)
	if err := os.WriteFile(filepath.Join(root, "agents", agentName, "SOUL.md"), []byte(soul), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func newOverrideKit(t *testing.T, root string, f *recordingFactory) *httptest.Server {
	t.Helper()
	kit, err := agentkit.New(context.Background(), agentkit.Config{Root: root, LLMFactory: f.factory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kit.Close() })
	mux := http.NewServeMux()
	mux.Handle("/agui/", kit.Handler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// postChatRun posts one AG-UI run through the kit handler and
// returns the raw SSE stream.
func postChatRun(t *testing.T, srv *httptest.Server, agent, thread, model, reasoning string) string {
	t.Helper()
	body := map[string]any{
		"threadId": thread,
		"runId":    "run-" + thread + "-" + model + "-" + reasoning,
		"messages": []map[string]any{
			{"id": "m-" + thread + "-" + model + "-" + reasoning, "role": "user", "content": "which model are you?"},
		},
	}
	data, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/agui/run_sse", strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agentkit-Agent", agent)
	req.Header.Set("X-Agentkit-Scope", "override-scope")
	if model != "" {
		req.Header.Set("X-Agentkit-Model", model)
	}
	if reasoning != "" {
		req.Header.Set("X-Agentkit-Reasoning", reasoning)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST run_sse: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 1<<20)
	n := 0
	for {
		m, err := resp.Body.Read(buf[n:])
		n += m
		if err != nil || n >= len(buf) {
			break
		}
	}
	return string(buf[:n])
}

// Bab 7.5: X-Agentkit-Model overrides the main agent's model for
// one run; a later run without the header falls back to the config
// model (no leak).
func TestModelOverride_HeaderRun(t *testing.T) {
	root := writeModelRoot(t, "gamma", nil)
	f := &recordingFactory{}
	srv := newOverrideKit(t, root, f)

	// Run 1: with the override header the factory must be asked for
	// the override model and the reply must come from it.
	stream := postChatRun(t, srv, "gamma", "gamma-thread-1", "stub-alt", "")
	if !strings.Contains(stream, "RUN_FINISHED") {
		t.Fatalf("override run did not finish:\n%s", stream)
	}
	if !strings.Contains(stream, "MODEL_IS stub-alt") {
		t.Fatalf("override run did not use the override model:\n%s", stream)
	}
	found := false
	for _, n := range f.snapshot() {
		if n == "stub-alt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("factory never received the override model; got %v", f.snapshot())
	}

	// Run 2: same thread, no header — config model, and the factory
	// must not see the override again (no leak across runs).
	before := len(f.snapshot())
	stream = postChatRun(t, srv, "gamma", "gamma-thread-1", "", "")
	if !strings.Contains(stream, "MODEL_IS stub-default") {
		t.Fatalf("plain run did not use the config model:\n%s", stream)
	}
	for _, n := range f.snapshot()[before:] {
		if n == "stub-alt" {
			t.Fatalf("override leaked into a later run without the header; factory calls: %v", f.snapshot())
		}
	}
}

// Bab 7.5: when the provider declares an explicit model list, an
// override outside the list fails the run instead of being silently
// ignored.
func TestModelOverride_ListRejection(t *testing.T) {
	root := writeModelRoot(t, "zeta", []string{"stub-default"})
	f := &recordingFactory{}
	srv := newOverrideKit(t, root, f)

	stream := postChatRun(t, srv, "zeta", "zeta-thread-1", "stub-alt", "")
	if !strings.Contains(stream, "RUN_ERROR") {
		t.Fatalf("out-of-list override did not fail the run:\n%s", stream)
	}
	if !strings.Contains(stream, "stub-alt") {
		t.Fatalf("RUN_ERROR does not name the rejected model:\n%s", stream)
	}
	for _, n := range f.snapshot() {
		if n == "stub-alt" {
			t.Fatalf("factory was called with the rejected model; calls: %v", f.snapshot())
		}
	}
}

// Bab 7.5: X-Agentkit-Reasoning stamps a thinking level onto the
// main agent's model request for one run; a later run without the
// header carries no thinking config (no leak), and an unknown level
// fails the run with a clear error.
func TestReasoningOverride_HeaderRun(t *testing.T) {
	root := writeModelRoot(t, "iota", nil)
	f := &recordingFactory{}
	srv := newOverrideKit(t, root, f)

	// With the header: the model request carries the level.
	stream := postChatRun(t, srv, "iota", "iota-thread-high", "", "high")
	if !strings.Contains(stream, "RUN_FINISHED") {
		t.Fatalf("reasoning run did not finish:\n%s", stream)
	}
	if !strings.Contains(stream, "THINKING HIGH") {
		t.Fatalf("reasoning level did not reach the model request:\n%s", stream)
	}

	// "off" maps to a zero thinking budget (effort none on the wire).
	stream = postChatRun(t, srv, "iota", "iota-thread-off", "", "off")
	if !strings.Contains(stream, "THINKING_BUDGET 0") {
		t.Fatalf("reasoning off did not reach the model request:\n%s", stream)
	}

	// Without the header: no thinking config at all (no leak).
	stream = postChatRun(t, srv, "iota", "iota-thread-plain", "", "")
	if strings.Contains(stream, "THINKING") {
		t.Fatalf("reasoning leaked into a later run without the header:\n%s", stream)
	}
	if !strings.Contains(stream, "MODEL_IS stub-default") {
		t.Fatalf("plain run did not use the config model:\n%s", stream)
	}

	// Unknown level: the run fails and names the bad value.
	stream = postChatRun(t, srv, "iota", "iota-thread-turbo", "", "turbo")
	if !strings.Contains(stream, "RUN_ERROR") || !strings.Contains(stream, "turbo") {
		t.Fatalf("unknown reasoning level did not fail the run clearly:\n%s", stream)
	}
}
