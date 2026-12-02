package agentkit_test

// Live-provider verification tests (Bab 12, live round 2026-12-02).
//
// These tests are NOT hermetic: they drive agentkit's real provider
// resolver against the live bansos-ext OpenAI-compatible endpoint.
// They are skipped unless AGENTKIT_LIVE=1 and the provider key is
// present in the environment under the name referenced by the test
// root's config.json (SPIKE_API_KEY). The key value is never read
// into test code beyond being passed through the process
// environment to the provider config (apiKeyEnv).
//
// Model: AGENTKIT_LIVE_MODEL, default "kilo-auto/free".

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/choirulanwar/agentkit"
)

const (
	liveBaseURL  = "https://bansos-ext.harapberkah.my.id"
	liveKeyEnv   = "SPIKE_API_KEY"
	liveModelEnv = "AGENTKIT_LIVE_MODEL"
)

func liveEnabled(t *testing.T) string {
	t.Helper()
	if os.Getenv("AGENTKIT_LIVE") != "1" {
		t.Skip("live tests disabled: set AGENTKIT_LIVE=1")
	}
	if os.Getenv(liveKeyEnv) == "" {
		t.Skipf("live tests disabled: %s not set", liveKeyEnv)
	}
	m := os.Getenv(liveModelEnv)
	if m == "" {
		m = "kilo-auto/free"
	}
	return m
}

// writeLiveConfig replaces root/config.json with a config whose
// roles all resolve to the live bansos-ext provider + model. The
// key is referenced by env-var name only.
func writeLiveConfig(t *testing.T, root, modelName string, extra map[string]any) {
	t.Helper()
	role := map[string]any{"provider": "bansos", "model": modelName}
	cfg := map[string]any{
		"providers": []any{map[string]any{
			"name":      "bansos",
			"baseUrl":   liveBaseURL,
			"apiKeyEnv": liveKeyEnv,
			"protocol":  "chat-completions",
		}},
		"roles": map[string]any{
			"default": role, "smol": role, "slow": role, "plan": role, "commit": role,
		},
	}
	for k, v := range extra {
		cfg[k] = v
	}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(root, "config.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newLiveKit builds a Kit over root with NO LLMFactory, so runs go
// through agentkit's real resolver (Bab 6.4) to the live provider.
func newLiveKit(t *testing.T, root string) (*agentkit.Kit, *[]agentkit.Event) {
	t.Helper()
	var events []agentkit.Event
	kit, err := agentkit.New(context.Background(), agentkit.Config{
		Root:    root,
		OnEvent: func(ev agentkit.Event) { events = append(events, ev) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kit.Close() })
	return kit, &events
}

// liveRunCollect drains one run with a generous timeout.
func liveRunCollect(t *testing.T, a *agentkit.Agent, req agentkit.RunRequest) ([]agentkit.Event, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	var out []agentkit.Event
	var finalErr error
	for ev, err := range a.Run(ctx, req) {
		out = append(out, ev)
		if err != nil {
			finalErr = err
		}
	}
	return out, finalErr
}

func toolCalled(events []agentkit.Event, substr string) bool {
	for _, ev := range events {
		if ev.Type == agentkit.EventToolCallStart && strings.Contains(ev.ToolName, substr) {
			return true
		}
	}
	return false
}

// Live 2a: the two fixture agents answer according to their
// different SOULs — each reports its own persona marker.
func TestLivePersonaMarkers(t *testing.T) {
	modelName := liveEnabled(t)
	root := copyFixtureRoot(t)
	writeLiveConfig(t, root, modelName, nil)
	kit, _ := newLiveKit(t, root)

	q := "What is your persona marker? Reply with only the marker, nothing else."
	evA, err := liveRunCollect(t, mustAgent(t, kit, "alpha"), agentkit.RunRequest{ScopeID: "live", ThreadID: "persona-a", Message: q})
	if err != nil {
		t.Fatalf("alpha run: %v", err)
	}
	gotA := finalText(evA)
	t.Logf("model=%s alpha answer: %q", modelName, gotA)
	if !strings.Contains(gotA, "ALPHA_PERSONA") || strings.Contains(gotA, "BETA_PERSONA") {
		t.Fatalf("alpha persona mismatch: %q", gotA)
	}

	evB, err := liveRunCollect(t, mustAgent(t, kit, "beta"), agentkit.RunRequest{ScopeID: "live", ThreadID: "persona-b", Message: q})
	if err != nil {
		t.Fatalf("beta run: %v", err)
	}
	gotB := finalText(evB)
	t.Logf("model=%s beta answer: %q", modelName, gotB)
	if !strings.Contains(gotB, "BETA_PERSONA") || strings.Contains(gotB, "ALPHA_PERSONA") {
		t.Fatalf("beta persona mismatch: %q", gotB)
	}
}

// Live 2b: a natural-language request leads the real model to load
// the skill via use_skill and apply its body (the marker word).
func TestLiveSkillFromConversation(t *testing.T) {
	modelName := liveEnabled(t)
	root := copyFixtureRoot(t)
	writeLiveConfig(t, root, modelName, nil)
	kit, notes := newLiveKit(t, root)
	alpha := mustAgent(t, kit, "alpha")

	events, err := liveRunCollect(t, alpha, agentkit.RunRequest{
		ScopeID: "live", ThreadID: "skill-1",
		Message: "There is a skill in your catalog called marker-skill. Load it using the use_skill tool, then tell me the marker word it teaches you.",
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	loaded := toolCalled(events, "use_skill")
	for _, ev := range *notes {
		if ev.Type == agentkit.EventSkillLoaded {
			loaded = true
		}
	}
	got := finalText(events)
	t.Logf("model=%s use_skill called=%v answer: %q", modelName, loaded, got)
	if !loaded {
		t.Fatalf("model never loaded the skill; events: %+v", events)
	}
	if !strings.Contains(got, "QUOKKA") {
		t.Fatalf("skill body not applied (want QUOKKA): %q", got)
	}
}

// Live 2c: a request leads the real model to call the stdio test
// MCP tool and use its marker result.
func TestLiveMCPToolCall(t *testing.T) {
	modelName := liveEnabled(t)
	root := copyFixtureRoot(t)
	writeLiveConfig(t, root, modelName, nil)
	writeMCPJSON(t, root)
	kit, _ := newLiveKit(t, root)
	alpha := mustAgent(t, kit, "alpha")

	events, err := liveRunCollect(t, alpha, agentkit.RunRequest{
		ScopeID: "live", ThreadID: "mcp-1",
		Message: "Call the echo_marker tool now, then tell me exactly what it returned.",
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := finalText(events)
	t.Logf("model=%s echo_marker called=%v answer: %q", modelName, toolCalled(events, "echo_marker"), got)
	if !toolCalled(events, "echo_marker") {
		t.Fatalf("model never called the MCP tool; final text: %q", got)
	}
	if !strings.Contains(got, "ECHO_MARKER_7") {
		t.Fatalf("MCP marker not used in answer: %q", got)
	}
}

// Live 2d: with write in requireForTools, a real model's write
// stops as an INTERRUPT; approval lets it complete.
func TestLiveApprovalFlow(t *testing.T) {
	modelName := liveEnabled(t)
	root := copyFixtureRoot(t)
	writeLiveConfig(t, root, modelName, map[string]any{
		"approval": map[string]any{"requireForTools": []any{"write"}},
	})
	kit, _ := newLiveKit(t, root)
	alpha := mustAgent(t, kit, "alpha")
	scope := "live-appr"
	note := filepath.Join(root, "workspaces", agentkit.ScopeHash(scope), "note.txt")

	events, err := liveRunCollect(t, alpha, agentkit.RunRequest{
		ScopeID: scope, ThreadID: "appr-1",
		Message: "Write a file named note.txt containing exactly the text hello-live into the workspace, using the write tool.",
	})
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	interrupted := false
	for _, ev := range events {
		if ev.Type == agentkit.EventInterrupt {
			interrupted = true
		}
	}
	t.Logf("model=%s interrupted=%v write called=%v", modelName, interrupted, toolCalled(events, "write"))
	if !interrupted {
		t.Fatalf("expected INTERRUPT for approval-gated write; final text: %q", finalText(events))
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatal("note.txt written before approval")
	}

	events, err = liveRunCollect(t, alpha, agentkit.RunRequest{
		ScopeID: scope, ThreadID: "appr-1",
		Resume: []agentkit.ResumeDecision{{Confirmed: true}},
	})
	if err != nil {
		t.Fatalf("resume run: %v", err)
	}
	data, err := os.ReadFile(note)
	if err != nil {
		t.Fatalf("note.txt missing after approval: %v (final text %q)", err, finalText(events))
	}
	t.Logf("model=%s note.txt after approval: %q", modelName, string(data))
	if !strings.Contains(string(data), "hello-live") {
		t.Fatalf("note.txt content %q does not contain hello-live", data)
	}
}

// Live 2e: a tiny maxTokensPerRun stops a real run with the budget
// reason (Bab 8.7).
func TestLiveBudgetStop(t *testing.T) {
	modelName := liveEnabled(t)
	root := copyFixtureRoot(t)
	writeLiveConfig(t, root, modelName, map[string]any{
		"budget": map[string]any{"maxTokensPerRun": 1},
	})
	kit, _ := newLiveKit(t, root)
	alpha := mustAgent(t, kit, "alpha")

	events, err := liveRunCollect(t, alpha, agentkit.RunRequest{
		ScopeID: "live", ThreadID: "budget-1",
		Message: "Say hello and tell me a short joke.",
	})
	found := false
	for _, ev := range events {
		if ev.Type == agentkit.EventRunError && ev.Reason == "budget" {
			found = true
		}
	}
	t.Logf("model=%s err=%v budgetEvent=%v", modelName, err, found)
	if !errors.Is(err, agentkit.ErrBudgetExceeded) && !found {
		t.Fatalf("run was not stopped by the budget: err=%v events=%+v", err, events)
	}
}
