package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/choirulanwar/agentkit"
)

// scenarioIsolation: a run in scope A leaves no readable trace in
// scope B (history + workspace), mirroring Bab 12 gate 2.
func scenarioIsolation(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, nil)
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	if _, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "A", ThreadID: "t", Message: "WRITE_FILE"}); err != nil {
		return fail("scope A run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "workspaces", agentkit.ScopeHash("A"), "note.txt")); err != nil {
		return fail("scope A workspace file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "workspaces", agentkit.ScopeHash("B"), "note.txt")); !os.IsNotExist(err) {
		return fail("file leaked into scope B workspace")
	}
	hs, ok := kit.Store().(agentkit.SessionHistoryStore)
	if !ok {
		return fail("store has no history access")
	}
	histB, err := hs.History(ctx, "alpha", agentkit.ScopeHash("B"), "t")
	if err != nil && !errors.Is(err, os.ErrNotExist) && len(histB) > 0 {
		return fail("scope B history lookup: %v", err)
	}
	if len(histB) > 0 {
		return fail("scope B sees %d events of scope A", len(histB))
	}
	return pass("workspace + history isolated per scope hash")
}

// scenarioSkill: the marker skill is invoked from conversation and
// its body reaches the model only via use_skill (Bab 12 gate 3).
func scenarioSkill(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, nil)
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	text, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "USE_SKILL please"})
	if err != nil {
		return fail("run: %v", err)
	}
	if !strings.Contains(text, "SKILL_APPLIED QUOKKA") {
		return fail("skill body never applied, reply: %q", text)
	}
	return pass("use_skill delivered the body mid-conversation")
}

// scenarioMCP: the echo MCP tool answers for both agents
// (Bab 12 gate 4).
func scenarioMCP(ctx context.Context, env *Env) Result {
	if env.EchoMCPBinary == "" {
		return skip("echomcp test binary unavailable (build ./testdata/echomcp)")
	}
	root, err := buildRoot(env, nil)
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	for _, name := range []string{"alpha", "beta"} {
		text, _, err := runText(ctx, kit, name, agentkit.RunRequest{ScopeID: "s", ThreadID: "t-" + name, Message: "USE_MCP"})
		if err != nil {
			return fail("%s run: %v", name, err)
		}
		if !strings.Contains(text, "MCP_RESULT ECHO_MARKER_7") {
			return fail("%s reply: %q", name, text)
		}
	}
	return pass("echo_marker callable by both agents")
}

// scenarioSubagent: the built-in worker completes via
// goal_complete and the parent receives its result (Bab 8.4).
func scenarioSubagent(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, nil)
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	text, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "CALL_WORKER"})
	if err != nil {
		return fail("run: %v", err)
	}
	if !strings.Contains(text, "PARENT_GOT_WORKER") {
		return fail("parent reply: %q", text)
	}
	return pass("worker subagent completed and reported back")
}

// scenarioAutocompact: with a tiny context window, history is
// compacted and the summary event lands in the thread (Bab 5).
func scenarioAutocompact(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, func(cfg map[string]any) {
		providers := cfg["providers"].([]any)
		providers[0].(map[string]any)["contextWindow"] = 120
	})
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	long := strings.Repeat("x", 200)
	for i := 0; i < 5; i++ {
		if _, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "filler " + long}); err != nil {
			return fail("run %d: %v", i, err)
		}
	}
	hs := kit.Store().(agentkit.SessionHistoryStore)
	hist, err := hs.History(ctx, "alpha", agentkit.ScopeHash("s"), "t")
	if err != nil {
		return fail("history: %v", err)
	}
	for _, ev := range hist {
		if ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if strings.Contains(p.Text, "[agentkit autocompact:") {
				return pass("autocompact summary event present in history")
			}
		}
	}
	return fail("no autocompact event after %d events", len(hist))
}

// scenarioApproval: a guarded tool interrupts; denial writes
// nothing; approval executes (Bab 8.7).
func scenarioApproval(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, func(cfg map[string]any) {
		cfg["approval"] = map[string]any{"requireForTools": []any{"write"}}
	})
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	note := filepath.Join(root, "workspaces", agentkit.ScopeHash("s"), "note.txt")
	_, events, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "WRITE_FILE"})
	if err != nil {
		return fail("run: %v", err)
	}
	interrupted := false
	for _, ev := range events {
		if ev.Type == agentkit.EventInterrupt {
			interrupted = true
		}
	}
	if !interrupted {
		return fail("write did not interrupt for approval")
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		return fail("file written before approval")
	}
	if _, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: false}}}); err != nil {
		return fail("deny resume: %v", err)
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		return fail("file written after denial")
	}
	if _, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "WRITE_FILE"}); err != nil {
		return fail("second run: %v", err)
	}
	if _, _, err := runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: true}}}); err != nil {
		return fail("approve resume: %v", err)
	}
	if _, err := os.Stat(note); err != nil {
		return fail("file missing after approval: %v", err)
	}
	return pass("interrupt → deny (no write) → approve (write executed)")
}

// scenarioBudget: usage above maxTokensPerRun stops the run with
// ErrBudgetExceeded (Bab 8.7).
func scenarioBudget(ctx context.Context, env *Env) Result {
	root, err := buildRoot(env, func(cfg map[string]any) {
		cfg["budget"] = map[string]any{"maxTokensPerRun": 50}
	})
	if err != nil {
		return fail("build root: %v", err)
	}
	defer os.RemoveAll(root)
	kit, err := newKit(ctx, root, &stubModel{Usage: 100})
	if err != nil {
		return fail("new kit: %v", err)
	}
	defer kit.Close()
	_, _, err = runText(ctx, kit, "alpha", agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"})
	if !errors.Is(err, agentkit.ErrBudgetExceeded) {
		return fail("run error = %v, want ErrBudgetExceeded", err)
	}
	return pass("run stopped with budget reason")
}
