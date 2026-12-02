package agentkit_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/choirulanwar/agentkit"
)

// Bab 12 gate 1: two agents with different SOULs answer in their
// own personas from the same root.
func TestGate1_TwoPersonas(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)

	alpha := mustAgent(t, kit, "alpha")
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s1", ThreadID: "t1", Message: "hello"})
	if err != nil {
		t.Fatalf("alpha run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "from ALPHA") {
		t.Fatalf("alpha reply missing persona: %q", got)
	}

	beta := mustAgent(t, kit, "beta")
	events, err = runCollect(t, beta, agentkit.RunRequest{ScopeID: "s1", ThreadID: "t1", Message: "hello"})
	if err != nil {
		t.Fatalf("beta run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "from BETA") {
		t.Fatalf("beta reply missing persona: %q", got)
	}
}

// Gate A (Bab 12 gate 2): scope isolation — session histories and
// workspace files of scope A are invisible to scope B, and session
// files land under distinct scope-hash paths.
func TestGateA_ScopeIsolation(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	// Scope A writes a file into its own workspace.
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "scope-A", ThreadID: "shared-thread", Message: "WRITE_FILE"})
	if err != nil {
		t.Fatalf("scope A run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "WRITE_DONE") {
		t.Fatalf("scope A write did not complete: %q", got)
	}
	hashA := agentkit.ScopeHash("scope-A")
	hashB := agentkit.ScopeHash("scope-B")
	noteA := filepath.Join(root, "workspaces", hashA, "note.txt")
	if _, err := os.Stat(noteA); err != nil {
		t.Fatalf("note.txt not in scope A workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "workspaces", hashB, "note.txt")); !os.IsNotExist(err) {
		t.Fatalf("note.txt leaked into scope B workspace")
	}

	// Scope B, same thread ID: must not see A's file content.
	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "scope-B", ThreadID: "shared-thread", Message: "READ_NOTE"})
	if err != nil {
		t.Fatalf("scope B run: %v", err)
	}
	if got := finalText(events); strings.Contains(got, "hello-agentkit") {
		t.Fatalf("scope B read scope A's file content: %q", got)
	}

	// Session files under distinct scope-hash paths.
	for _, h := range []string{hashA, hashB} {
		p := filepath.Join(root, "sessions", "alpha", h, "shared-thread.jsonl")
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("session file missing for scope hash %s: %v", h, err)
		}
	}
	// Histories are disjoint: A's history contains the write call,
	// B's does not contain A's user message.
	hs := kit.Store().(agentkit.SessionHistoryStore)
	histB, err := hs.History(context.Background(), "alpha", hashB, "shared-thread")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range histB {
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if strings.Contains(p.Text, "WRITE_FILE") {
					t.Fatalf("scope B history contains scope A's message")
				}
			}
		}
	}
}

// Gate B (Bab 12 gate 3, skill half): the assembled instruction
// carries the catalog line only — never the skill body — and the
// body reaches the model only through use_skill.
func TestGateB_SkillsProgressiveDisclosure(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "USE_SKILL please"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "SKILL_APPLIED QUOKKA") {
		t.Fatalf("skill body never reached the model: %q", got)
	}
	// The first request's system instruction must contain the
	// catalog (name + description) but NOT the body marker.
	if len(stub.Requests) == 0 {
		t.Fatal("stub saw no requests")
	}
	sys := systemText(stub.Requests[0])
	if !strings.Contains(sys, "marker-skill") || !strings.Contains(sys, "Teaches the marker protocol") {
		t.Fatalf("catalog line missing from instruction: %q", sys)
	}
	if strings.Contains(sys, "SKILL_BODY_MARKER_42") {
		t.Fatalf("skill BODY leaked into the system instruction")
	}
	// use_skill was actually called.
	found := false
	for _, ev := range events {
		if ev.Type == agentkit.EventToolCallStart && ev.ToolName == "use_skill" {
			found = true
		}
	}
	if !found {
		t.Fatal("use_skill tool call not in event stream")
	}
}

// Gate B2: a skill installed by writing a file is usable on the
// next run without restarting the Kit (Bab 12 gate 3).
func TestGateB2_SkillInstalledLive(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	// Install a new skill by writing files only.
	dir := filepath.Join(root, "skills", "late-skill")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: late-skill\ndescription: Installed after boot\n---\nLate body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "hello"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	_ = events
	sys := systemText(stub.Requests[len(stub.Requests)-1])
	if !strings.Contains(sys, "late-skill") {
		t.Fatalf("newly installed skill not in next run's catalog: %q", sys)
	}
	// And it is callable from conversation in that same next-run
	// world (Bab 12 gate 3, full form).
	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "USE_SKILL_LATE please"})
	if err != nil {
		t.Fatalf("late skill run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "LATE_SKILL_APPLIED") {
		t.Fatalf("late-installed skill not callable from conversation: %q", got)
	}
}

// Gate C (Bab 12 gate 4): the test MCP server's tool is offered to
// BOTH agents and calling it returns the marker; a broken server in
// the same directory is skipped without failing the run.
func TestGateC_MCPGlobalDirectory(t *testing.T) {
	root := copyFixtureRoot(t)
	writeMCPJSON(t, root)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)

	for _, name := range []string{"alpha", "beta"} {
		a := mustAgent(t, kit, name)
		events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "s", ThreadID: "t-" + name, Message: "USE_MCP"})
		if err != nil {
			t.Fatalf("%s run: %v", name, err)
		}
		if got := finalText(events); !strings.Contains(got, "MCP_RESULT ECHO_MARKER_7") {
			t.Fatalf("%s: MCP marker missing: %q", name, got)
		}
	}
	// The echo tool was in the assembled toolset (seen by the stub
	// as a request tool) for both agents.
	seen := 0
	for _, req := range stub.Requests {
		if toolNameContaining(req, "echo_marker") != "" {
			seen++
		}
	}
	if seen < 2 {
		t.Fatalf("echo_marker tool offered in %d requests, want >= 2 (both agents)", seen)
	}
}

// Gate C2 (Bab 12 gate 4, HTTP half): an HTTP MCP server behind
// Bearer auth is callable by BOTH agents and its tool returns the
// marker; the transport in mcp.go must really send the header.
func TestGateC2_MCPHTTPBearer(t *testing.T) {
	url, stop := startEchoHTTP(t, "test-token-123")
	defer stop()
	root := copyFixtureRoot(t)
	writeMCPConfig(t, root, map[string]any{
		"echohttp": map[string]any{
			"type":    "http",
			"url":     url,
			"headers": map[string]any{"Authorization": "Bearer test-token-123"},
		},
		"broken": map[string]any{
			"type":    "stdio",
			"command": filepath.Join(testBinDir, "does-not-exist-binary"),
		},
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)

	for _, name := range []string{"alpha", "beta"} {
		a := mustAgent(t, kit, name)
		events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "s", ThreadID: "t-http-" + name, Message: "USE_MCP_HTTP"})
		if err != nil {
			t.Fatalf("%s run: %v", name, err)
		}
		if got := finalText(events); !strings.Contains(got, "MCP_HTTP_RESULT ECHO_HTTP_MARKER") {
			t.Fatalf("%s: HTTP MCP marker missing: %q", name, got)
		}
	}
	seen := 0
	for _, req := range stub.Requests {
		if toolNameContaining(req, "echo_http") != "" {
			seen++
		}
	}
	if seen < 2 {
		t.Fatalf("echo_http tool offered in %d requests, want >= 2 (both agents)", seen)
	}
}

// Gate C2b: the Bearer token is really enforced — with a wrong
// token the HTTP server is skipped and the tool never appears.
func TestGateC2b_MCPHTTPWrongToken(t *testing.T) {
	url, stop := startEchoHTTP(t, "test-token-123")
	defer stop()
	root := copyFixtureRoot(t)
	writeMCPConfig(t, root, map[string]any{
		"echohttp": map[string]any{
			"type":    "http",
			"url":     url,
			"headers": map[string]any{"Authorization": "Bearer wrong-token"},
		},
	})
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "USE_MCP_HTTP"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "NO_MCP_HTTP_TOOL") {
		t.Fatalf("wrong-token server must not offer echo_http, got: %q", got)
	}
}

// Gate C3 (Bab 12 gate 4, live-edit half): a server appended to
// mcp.json after Kit.New is callable on the next run — no restart.
func TestGateC3_MCPConfigLiveEdit(t *testing.T) {
	url, stop := startEchoHTTP(t, "test-token-123")
	defer stop()
	root := copyFixtureRoot(t)
	writeMCPJSON(t, root) // stdio echo + broken
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t1", Message: "USE_MCP"})
	if err != nil {
		t.Fatalf("pre-edit run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "MCP_RESULT ECHO_MARKER_7") {
		t.Fatalf("stdio MCP marker missing before edit: %q", got)
	}

	// Live-edit mcp.json: add the HTTP server, keep the stdio one.
	writeMCPConfig(t, root, map[string]any{
		"echo": map[string]any{
			"type":    "stdio",
			"command": filepath.Join(testBinDir, "echomcp"),
		},
		"echohttp": map[string]any{
			"type":    "http",
			"url":     url,
			"headers": map[string]any{"Authorization": "Bearer test-token-123"},
		},
		"broken": map[string]any{
			"type":    "stdio",
			"command": filepath.Join(testBinDir, "does-not-exist-binary"),
		},
	})

	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t2", Message: "USE_MCP_HTTP"})
	if err != nil {
		t.Fatalf("post-edit run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "MCP_HTTP_RESULT ECHO_HTTP_MARKER") {
		t.Fatalf("newly installed HTTP MCP server not callable on next run: %q", got)
	}
	// The pre-existing stdio server still works after the edit.
	events, err = runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t3", Message: "USE_MCP"})
	if err != nil {
		t.Fatalf("post-edit stdio run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "MCP_RESULT ECHO_MARKER_7") {
		t.Fatalf("stdio MCP server broke after mcp.json edit: %q", got)
	}
}

// Gate D (Bab 12 gate 7, persistence half): a new Kit on the same
// root sees the intact history of the same (agent, scope, thread),
// and a run on the new Kit continues that history.
func TestGateD_PersistenceAcrossKits(t *testing.T) {
	root := copyFixtureRoot(t)
	stub1 := &stubModel{}
	kit1, _ := newStubKit(t, root, stub1, nil)
	alpha := mustAgent(t, kit1, "alpha")
	if _, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "thread-1", Message: "first message marker"}); err != nil {
		t.Fatalf("run on kit1: %v", err)
	}
	_ = kit1.Close()

	stub2 := &stubModel{}
	kit2, _ := newStubKit(t, root, stub2, nil)
	hs := kit2.Store().(agentkit.SessionHistoryStore)
	hist, err := hs.History(context.Background(), "alpha", agentkit.ScopeHash("s"), "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) < 2 {
		t.Fatalf("history after restart has %d events, want >= 2", len(hist))
	}
	found := false
	for _, ev := range hist {
		if ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if strings.Contains(p.Text, "first message marker") {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatal("first message not in persisted history")
	}

	// Continue the thread on the new Kit: the model must see the
	// earlier message in its request contents.
	alpha2 := mustAgent(t, kit2, "alpha")
	if _, err := runCollect(t, alpha2, agentkit.RunRequest{ScopeID: "s", ThreadID: "thread-1", Message: "second message"}); err != nil {
		t.Fatalf("run on kit2: %v", err)
	}
	if len(stub2.Requests) == 0 {
		t.Fatal("stub2 saw no requests")
	}
	if !strings.Contains(allText(stub2.Requests[0]), "first message marker") {
		t.Fatal("resumed run did not include prior history in the model request")
	}
}

// Gate E (Bab 12 gates 9a/transport): Kit.Handler() mounted on an
// httptest server answers an AG-UI RunAgentInput POST with an SSE
// stream containing the run's events.
func TestGateE_HandlerAGUI(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, nil)

	mux := http.NewServeMux()
	mux.Handle("/agui/", kit.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body := map[string]any{
		"threadId": "web-thread-1",
		"runId":    "web-run-1",
		"messages": []map[string]any{
			{"id": "m1", "role": "user", "content": "hello from the web"},
		},
	}
	data, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/agui/run_sse", strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agentkit-Agent", "alpha")
	req.Header.Set("X-Agentkit-Scope", "web-scope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST run_sse: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		buf := make([]byte, 4096)
		n, _ := resp.Body.Read(buf)
		t.Fatalf("status %d: %s", resp.StatusCode, string(buf[:n]))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content type %q, want SSE", ct)
	}
	buf := make([]byte, 1<<20)
	n := 0
	for {
		m, err := resp.Body.Read(buf[n:])
		n += m
		if err != nil || n >= len(buf) {
			break
		}
	}
	stream := string(buf[:n])
	if !strings.Contains(stream, "RUN_STARTED") {
		t.Fatalf("SSE stream missing RUN_STARTED:\n%s", stream)
	}
	if !strings.Contains(stream, "STUB_REPLY") {
		t.Fatalf("SSE stream missing the stub reply:\n%s", stream)
	}
	if !strings.Contains(stream, "RUN_FINISHED") {
		t.Fatalf("SSE stream missing RUN_FINISHED:\n%s", stream)
	}
	// The handler run landed in the same JSONL store, keyed by the
	// hashed scope from the header.
	hs := kit.Store().(agentkit.SessionHistoryStore)
	hist, err := hs.History(context.Background(), "alpha", agentkit.ScopeHash("web-scope"), "web-thread-1")
	if err != nil {
		t.Fatalf("handler run not persisted under scope hash: %v", err)
	}
	if len(hist) == 0 {
		t.Fatal("handler run persisted no events")
	}
}
