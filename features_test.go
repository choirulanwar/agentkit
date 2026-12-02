package agentkit_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
	"github.com/choirulanwar/agentkit/codingpack"
	"github.com/choirulanwar/agentkit/kittools"
	"github.com/choirulanwar/agentkit/memorypack"
)

// Bab 8.7: a tool in approval.requireForTools stops the run as an
// interrupt; denial returns control without executing; approval
// executes.
func TestApprovalInterruptAndResume(t *testing.T) {
	root := copyFixtureRoot(t)
	mutateConfig(t, root, func(m map[string]any) {
		m["approval"] = map[string]any{"requireForTools": []any{"write"}}
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")
	note := filepath.Join(root, "workspaces", agentkit.ScopeHash("s"), "note.txt")

	// 1. The write stops as an interrupt; nothing is written.
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "WRITE_FILE"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	interrupted := false
	for _, ev := range events {
		if ev.Type == agentkit.EventInterrupt {
			interrupted = true
		}
	}
	if !interrupted {
		t.Fatalf("expected INTERRUPT event, got %+v", events)
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatal("file written before approval")
	}

	// 2. Denial: run resumes and completes; file still absent.
	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: false}}})
	if err != nil {
		t.Fatalf("resume-deny run: %v", err)
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatal("file written after denial")
	}

	// 3. Fresh attempt, then approval: the write executes.
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "WRITE_FILE"}); err != nil {
		t.Fatalf("second write run: %v", err)
	}
	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: true}}})
	if err != nil {
		t.Fatalf("resume-approve run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "WRITE_DONE") {
		t.Fatalf("approved write did not complete: %q", got)
	}
	data, err := os.ReadFile(note)
	if err != nil {
		t.Fatalf("note missing after approval: %v", err)
	}
	if string(data) != "hello-agentkit" {
		t.Fatalf("note content %q", data)
	}
}

// Bab 8.7: the hard budget stops the run with a budget-reason
// RUN_ERROR wrapping ErrBudgetExceeded.
func TestBudgetStopsRun(t *testing.T) {
	root := copyFixtureRoot(t)
	mutateConfig(t, root, func(m map[string]any) {
		m["budget"] = map[string]any{"maxTokensPerRun": 50}
	})
	stub := &stubModel{Usage: 100}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"})
	if !errors.Is(err, agentkit.ErrBudgetExceeded) {
		t.Fatalf("run error = %v, want ErrBudgetExceeded", err)
	}
	found := false
	for _, ev := range events {
		if ev.Type == agentkit.EventRunError && ev.Reason == "budget" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no budget RUN_ERROR event in %+v", events)
	}
}

// Bab 5: a session whose last model event holds an unanswered
// function call is repaired with a synthetic response at turn
// start instead of crashing the provider call.
func TestDanglingToolCallRepair(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	ctx := context.Background()
	store := kit.Store()
	hash := agentkit.ScopeHash("s")
	if _, err := store.Create(ctx, &session.CreateRequest{AppName: "alpha", UserID: hash, SessionID: "t"}); err != nil {
		t.Fatal(err)
	}
	userEv := &session.Event{Author: "user", LLMResponse: model.LLMResponse{Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "do a thing"}}}}}
	userEv.ID = "ev-user-1"
	userEv.Timestamp = time.Now()
	if err := store.AppendEvent(ctx, mustGetSession(t, store, hash), userEv); err != nil {
		t.Fatal(err)
	}
	modelEv := &session.Event{Author: "alpha", LLMResponse: model.LLMResponse{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "write", Args: map[string]any{"path": "x.txt"}}},
	}}}}
	modelEv.ID = "ev-model-1"
	modelEv.Timestamp = time.Now()
	if err := store.AppendEvent(ctx, mustGetSession(t, store, hash), modelEv); err != nil {
		t.Fatal(err)
	}

	alpha := mustAgent(t, kit, "alpha")
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "continue please"})
	if err != nil {
		t.Fatalf("run after dangling call: %v", err)
	}
	// The stub answers WRITE_DONE when it sees the (synthetic)
	// write response — any non-empty completion proves the run
	// survived the dangling call.
	if got := finalText(events); got == "" {
		t.Fatalf("run produced no reply after repair")
	}
	// The stub's first request must contain a function response
	// answering call-1 (the repair), or the provider would 400.
	if len(stub.Requests) == 0 {
		t.Fatal("no requests recorded")
	}
	found := false
	for _, c := range stub.Requests[0].Contents {
		for _, p := range c.Parts {
			if p.FunctionResponse != nil && p.FunctionResponse.ID == "call-1" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("dangling call-1 was not answered in the model request")
	}
}

func mustGetSession(t *testing.T, store agentkit.SessionStore, hash string) session.Session {
	t.Helper()
	resp, err := store.Get(context.Background(), &session.GetRequest{AppName: "alpha", UserID: hash, SessionID: "t"})
	if err != nil {
		t.Fatal(err)
	}
	return resp.Session
}

// Bab 5: autocompact summarizes old history past 80% of the
// context window and preserves the plan (session state).
func TestAutocompactPreservesPlan(t *testing.T) {
	root := copyFixtureRoot(t)
	mutateConfig(t, root, func(m map[string]any) {
		providers := m["providers"].([]any)
		providers[0].(map[string]any)["contextWindow"] = 120
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	long := strings.Repeat("x", 200)
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "MAKE_PLAN " + long}); err != nil {
		t.Fatalf("plan run: %v", err)
	}
	for i := 0; i < 4; i++ {
		if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "filler " + long}); err != nil {
			t.Fatalf("filler run %d: %v", i, err)
		}
	}
	// One more run: compaction (if triggered) has happened by now;
	// the plan must still be readable through the plan tool.
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "GET_PLAN"})
	if err != nil {
		t.Fatalf("get plan run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "step one") {
		t.Fatalf("plan lost after autocompact window pressure: %q", got)
	}
	hs := kit.Store().(agentkit.SessionHistoryStore)
	hist, err := hs.History(context.Background(), "alpha", agentkit.ScopeHash("s"), "t")
	if err != nil {
		t.Fatal(err)
	}
	compacted := false
	for _, ev := range hist {
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if strings.Contains(p.Text, "[agentkit autocompact:") {
					compacted = true
				}
			}
		}
	}
	if !compacted {
		t.Fatal("autocompact summary event not found in history")
	}
}

// Bab 8.4: an in-process subagent runs as a tool and its completion
// is reported via OnEvent.
func TestSubagentInProcess(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, notes := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "CALL_WORKER"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "PARENT_GOT_WORKER") {
		t.Fatalf("parent did not receive worker result: %q", got)
	}
	found := false
	for _, ev := range *notes {
		if ev.Type == agentkit.EventSubagentCompleted {
			found = true
		}
	}
	if !found {
		t.Fatal("no EventSubagentCompleted notification")
	}
}

// Bab 8.4: a process-mode subagent runs its command with the task
// on stdin; the parent validates exit code + output.
func TestSubagentProcessMode(t *testing.T) {
	root := copyFixtureRoot(t)
	dir := filepath.Join(root, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := "---\nname: wtest\ndescription: Echo worker\nmode: process\ncommand: cat\n---\nEcho the task.\n"
	if err := os.WriteFile(filepath.Join(dir, "wtest.md"), []byte(def), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := &stubModel{}
	// Process-mode subagents live in the coding pack (Bab 9.2).
	kit, _ := newStubKit(t, root, stub, func(c *agentkit.Config) {
		on := true
		c.CodingPack = &on
	})
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "CALL_PROC"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "hello-proc") {
		t.Fatalf("process subagent output missing: %q", got)
	}
}

// Bab 8.4 + 9.2: a process-mode subagent with worktree=true runs
// inside an isolated git worktree: its marker file lands in the
// worktree (never the main repo) and the worktree is cleaned up.
func TestSubagentProcessWorktree(t *testing.T) {
	repo := t.TempDir()
	gitCmd(t, repo, "init")
	gitCmd(t, repo, "config", "user.email", "t@example.com")
	gitCmd(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", ".")
	gitCmd(t, repo, "commit", "-m", "init")

	root := copyFixtureRoot(t)
	dir := filepath.Join(root, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := "---\nname: wtestwt\ndescription: Worktree echo worker\nmode: process\nworktree: true\ncommand: pwd > pwd.txt && echo WT_MARKER > marker.txt && cat marker.txt && cat pwd.txt\n---\nEcho the task in a worktree.\n"
	if err := os.WriteFile(filepath.Join(dir, "wtestwt.md"), []byte(def), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, func(c *agentkit.Config) {
		on := true
		c.CodingPack = &on
	})
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Workspace: repo, Message: "CALL_WT"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := finalText(events)
	if !strings.Contains(got, "WT_MARKER") {
		t.Fatalf("worktree subagent marker missing: %q", got)
	}
	if !strings.Contains(got, ".agentkit-worktrees") {
		t.Fatalf("subagent did not run inside a worktree (pwd has no .agentkit-worktrees): %q", got)
	}
	// The marker file must NOT exist in the main repo.
	if _, err := os.Stat(filepath.Join(repo, "marker.txt")); !os.IsNotExist(err) {
		t.Fatal("marker.txt leaked into the main repo")
	}
	// The worktree must be gone after completion.
	if _, err := os.Stat(filepath.Join(repo, ".agentkit-worktrees")); !os.IsNotExist(err) {
		t.Fatal("worktree directory not cleaned up after completion")
	}
	out, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	if strings.Contains(string(out), ".agentkit-worktrees") {
		t.Fatalf("worktree still registered after completion:\n%s", out)
	}
}

// Bab 8.4: timeoutSeconds is enforced for IN-PROCESS subagents —
// a child whose model never returns is stopped at the deadline and
// the parent run reports the timeout instead of hanging.
func TestSubagentInProcessTimeout(t *testing.T) {
	root := copyFixtureRoot(t)
	dir := filepath.Join(root, "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	def := "---\nname: slowpoke\ndescription: Slow subagent\nmode: in-process\ntimeoutSeconds: 1\n---\nYou are a slow subagent. SLOWPOKE_MARKER\n"
	if err := os.WriteFile(filepath.Join(dir, "slowpoke.md"), []byte(def), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := &stubModel{BlockSys: "SLOWPOKE_MARKER"}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	start := time.Now()
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "CALL_SLOW"})
	elapsed := time.Since(start)
	if elapsed > 15*time.Second {
		t.Fatalf("run took %s, in-process timeout not enforced", elapsed)
	}
	if err != nil {
		t.Fatalf("run error: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "SLOW_TIMED_OUT") {
		t.Fatalf("parent did not report the subagent timeout: %q", got)
	}
}

// Bab 8.7: denyBashPatterns reject a command before it runs; an
// allowed command runs under the supervisor.
func TestBashPolicyAndRun(t *testing.T) {
	root := copyFixtureRoot(t)
	mutateConfig(t, root, func(m map[string]any) {
		m["approval"] = map[string]any{"denyBashPatterns": []any{"rm -rf"}}
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t1", Message: "RUN_BASH: rm -rf /tmp/whatever"})
	if err != nil {
		t.Fatalf("deny run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "denied by agentkit bash policy") {
		t.Fatalf("dangerous command not denied: %q", got)
	}

	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t2", Message: "RUN_BASH: echo hello-bash"})
	if err != nil {
		t.Fatalf("echo run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "hello-bash") {
		t.Fatalf("bash output missing: %q", got)
	}
}

// Bab 8.1: a transient model failure is retried and the run still
// completes.
func TestTransientModelRetry(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{Failures: []error{errors.New("503 service unavailable")}}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "STUB_REPLY") {
		t.Fatalf("retry did not recover: %q", got)
	}
}

// Bab 5: CloseThread writes a closing summary event.
func TestCloseThreadSummary(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	summary, err := kit.CloseThread(context.Background(), "alpha", "s", "t")
	if err != nil {
		t.Fatalf("CloseThread: %v", err)
	}
	if !strings.Contains(summary, "SUMMARY_TEXT") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	hs := kit.Store().(agentkit.SessionHistoryStore)
	hist, err := hs.History(context.Background(), "alpha", agentkit.ScopeHash("s"), "t")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range hist {
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if strings.Contains(p.Text, "[agentkit session summary]") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("session summary event not in history")
	}
}

// Bab 9.2: git tools over a real repository + hunk parsing.
func TestGitToolsAndHunks(t *testing.T) {
	repo := t.TempDir()
	gitCmd(t, repo, "init")
	gitCmd(t, repo, "config", "user.email", "t@example.com")
	gitCmd(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", ".")
	gitCmd(t, repo, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("line1\nline2 changed\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, func(c *agentkit.Config) {
		on := true
		c.CodingPack = &on
	})
	alpha := mustAgent(t, kit, "alpha")
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Workspace: repo, Message: "GIT_DIFF"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "line2 changed") {
		t.Fatalf("git_diff output missing change: %q", got)
	}

	hunks := codingpack.ParseDiffHunks("diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1,2 +1,3 @@\n line1\n-line2\n+line2 changed\n+line3\n")
	if len(hunks) != 1 || hunks[0].NewStart != 1 || hunks[0].NewLines != 3 {
		t.Fatalf("hunks parsed wrong: %+v", hunks)
	}
}

func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// Bab 9.2: the worktree manager isolates work in
// .agentkit-worktrees inside the repo.
func TestWorktreeManager(t *testing.T) {
	repo := t.TempDir()
	gitCmd(t, repo, "init")
	gitCmd(t, repo, "config", "user.email", "t@example.com")
	gitCmd(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", ".")
	gitCmd(t, repo, "commit", "-m", "init")

	mgr := codingpack.NewWorktreeManager(repo)
	wt, cleanup, err := mgr.Create(context.Background(), "task-1")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer cleanup()
	if !strings.Contains(wt, ".agentkit-worktrees") {
		t.Fatalf("worktree path %q not under .agentkit-worktrees", wt)
	}
	if _, err := os.Stat(filepath.Join(wt, "a.txt")); err != nil {
		t.Fatalf("worktree missing repo files: %v", err)
	}
}

// Bab 9.2: LSP diagnostics + formatting against the fake language
// server fixture.
func TestLSPWithFakeServer(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := codingpack.NewLSPManager(map[string][]string{
		"go": {filepath.Join(testBinDir, "fakelsp")},
	})
	defer mgr.Close()
	ctx := context.Background()
	diags, err := mgr.Diagnostics(ctx, ws, "main.go")
	if err != nil {
		t.Fatalf("Diagnostics: %v", err)
	}
	found := false
	for _, d := range diags {
		if strings.Contains(d.Message, "FAKE_DIAG") {
			found = true
		}
	}
	if !found {
		t.Fatalf("fake diagnostic missing: %+v", diags)
	}
	if err := mgr.Format(ctx, ws, "main.go"); err != nil {
		t.Fatalf("Format: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "formatted by fakelsp") {
		t.Fatalf("format edit not applied: %q", data)
	}
}

// Bab 9.3: memory pack — direct store semantics plus a full run
// (store in one run, search in another).
func TestMemoryPack(t *testing.T) {
	dir := t.TempDir()
	fs := memorypack.NewFileStore(dir)
	ctx := context.Background()
	if _, err := fs.Store(ctx, memorypack.Entry{Layer: memorypack.LayerFacts, Text: "the sky is blue"}); err != nil {
		t.Fatal(err)
	}
	hits, err := fs.Search(ctx, "sky", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Text, "sky is blue") {
		t.Fatalf("search hits: %+v", hits)
	}

	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, func(c *agentkit.Config) {
		on := true
		c.MemoryPack = &on
	})
	alpha := mustAgent(t, kit, "alpha")
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "MEM_STORE"}); err != nil {
		t.Fatalf("store run: %v", err)
	}
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "MEM_SEARCH"})
	if err != nil {
		t.Fatalf("search run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "sky is blue") {
		t.Fatalf("memory search through run missing entry: %q", got)
	}
}

// Bab 8.8: the run-end summary carries metering — tokens, tools
// called, duration — on the RUN_FINISHED event and via OnEvent.
func TestMeteringSummary(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, notes := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "WRITE_FILE"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var m *agentkit.RunMetering
	for _, ev := range events {
		if ev.Type == agentkit.EventRunFinished && ev.Metering != nil {
			m = ev.Metering
		}
	}
	if m == nil {
		t.Fatal("RUN_FINISHED carried no metering")
	}
	if m.TotalTokens <= 0 {
		t.Fatalf("metering total tokens = %d", m.TotalTokens)
	}
	foundTool := false
	for _, name := range m.ToolsCalled {
		if name == "write" {
			foundTool = true
		}
	}
	if !foundTool {
		t.Fatalf("metering tools = %v, want write", m.ToolsCalled)
	}
	if m.TokensByRole["default"] <= 0 {
		t.Fatalf("metering tokensByRole = %v", m.TokensByRole)
	}
	// OnEvent received the same summary.
	seen := false
	for _, ev := range *notes {
		if ev.Type == agentkit.EventRunFinished && ev.Metering != nil {
			seen = true
		}
	}
	if !seen {
		t.Fatal("OnEvent did not receive the metering summary")
	}
}

// Bab 8.9: multimodal parts pass through to the model request
// unchanged (inline image data + file reference).
func TestMultimodalPartsPassThrough(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")
	_, err := runCollect(t, alpha, agentkit.RunRequest{
		ScopeID: "s", ThreadID: "t", Message: "look at this",
		Parts: []agentkit.Part{
			{Kind: "image", Data: "aGVsbG8=", MimeType: "image/png"}, // "hello"
			{Kind: "document", URL: "https://example.com/spec.pdf", MimeType: "application/pdf"},
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(stub.Requests) == 0 {
		t.Fatal("no requests")
	}
	var inline, fileRef bool
	for _, c := range stub.Requests[0].Contents {
		for _, p := range c.Parts {
			if p.InlineData != nil && string(p.InlineData.Data) == "hello" && p.InlineData.MIMEType == "image/png" {
				inline = true
			}
			if p.FileData != nil && p.FileData.FileURI == "https://example.com/spec.pdf" {
				fileRef = true
			}
		}
	}
	if !inline || !fileRef {
		t.Fatalf("parts did not reach the model: inline=%v fileRef=%v", inline, fileRef)
	}
}

// Bab 8.6: shell hooks from config.json fire on turn boundaries.
func TestShellHooks(t *testing.T) {
	root := copyFixtureRoot(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	mutateConfig(t, root, func(m map[string]any) {
		m["hooks"] = []any{map[string]any{"event": "beforeTurn", "command": "touch " + marker}}
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("beforeTurn hook did not run: %v", err)
	}
}

// Bab 8.4 (optional ACP): the default spawner is an honest stub —
// it errors clearly instead of pretending to run an external
// agent; mode=acp definitions parse.
func TestACPStubSpawner(t *testing.T) {
	_, err := agentkit.StubSpawner{}.Spawn(context.Background(), agentkit.SubagentDef{Name: "ext"}, "task")
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("stub spawner error = %v", err)
	}
	def, err := agentkit.ParseSubagentDef("ext", "---\nname: ext\ndescription: external\nmode: acp\n---\nBody.\n")
	if err != nil {
		t.Fatalf("parse acp def: %v", err)
	}
	if def.Mode != agentkit.SubagentModeACP {
		t.Fatalf("mode = %q", def.Mode)
	}
}

// Bab 5: the JSONL session store round-trips Create/Get/List/
// Delete and folds state deltas.
func TestSessionStoreBasics(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	ctx := context.Background()
	store := kit.Store()
	resp, err := store.Create(ctx, &session.CreateRequest{
		AppName: "alpha", UserID: "hash1", SessionID: "s1",
		State: map[string]any{"k": "v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ev := &session.Event{Author: "user", LLMResponse: model.LLMResponse{Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "hi"}}}}}
	ev.ID = "e1"
	ev.Timestamp = time.Now()
	ev.Actions.StateDelta = map[string]any{"k": "v2"}
	if err := store.AppendEvent(ctx, resp.Session, ev); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, &session.GetRequest{AppName: "alpha", UserID: "hash1", SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Session.Events().Len() != 1 {
		t.Fatalf("events = %d, want 1", got.Session.Events().Len())
	}
	v, err := got.Session.State().Get("k")
	if err != nil || v != "v2" {
		t.Fatalf("folded state k = %v, %v; want v2", v, err)
	}
	list, err := store.List(ctx, &session.ListRequest{AppName: "alpha", UserID: "hash1"})
	if err != nil || len(list.Sessions) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if err := store.Delete(ctx, &session.DeleteRequest{AppName: "alpha", UserID: "hash1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, &session.GetRequest{AppName: "alpha", UserID: "hash1", SessionID: "s1"}); err == nil {
		t.Fatal("deleted session still readable")
	}
}

// Bab 6.5: tool-output compactor redacts secrets, truncates with a
// marker, and dedupes repeated lines.
func TestCompactor(t *testing.T) {
	out := kittools.Compact("bash", map[string]any{
		"output": "token is sk-abcdef0123456789abcdef0123456789 ok",
	})
	s, _ := out["output"].(string)
	if strings.Contains(s, "sk-abcdef") {
		t.Fatalf("secret not redacted: %q", s)
	}
	big := strings.Repeat("a", kittools.MaxToolOutputBytes+5000)
	out = kittools.Compact("bash", map[string]any{"output": big})
	s, _ = out["output"].(string)
	if !strings.Contains(s, "agentkit compactor:") {
		t.Fatalf("truncation marker missing (len %d)", len(s))
	}
	if len(s) > kittools.MaxToolOutputBytes+200 {
		t.Fatalf("compacted output still %d bytes", len(s))
	}
	dup := "same line\nsame line\nsame line\nother\n"
	out = kittools.Compact("bash", map[string]any{"output": dup})
	s, _ = out["output"].(string)
	if strings.Count(s, "same line") != 1 {
		t.Fatalf("lines not deduped: %q", s)
	}
}

// Bab 6.5: the bash supervisor enforces timeouts and KillAll stops
// everything.
func TestSupervisorTimeoutAndKillAll(t *testing.T) {
	sup := kittools.NewSupervisor()
	ctx := context.Background()
	res, err := sup.Run(ctx, t.TempDir(), "sleep 30", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected timeout, got %+v", res)
	}
	done := make(chan struct{})
	go func() {
		_, _ = sup.Run(ctx, t.TempDir(), "sleep 30", 30*time.Second)
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for sup.Running() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	sup.KillAll()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("KillAll did not stop the running command")
	}
}
