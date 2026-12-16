package agentkit_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
)

// testBinDir holds the built echomcp/fakelsp helper binaries.
var testBinDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentkit-testbin")
	if err != nil {
		panic(err)
	}
	testBinDir = dir
	for _, pkg := range []string{"echomcp", "echohttp", "fakelsp"} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, pkg), "./testdata/"+pkg)
		cmd.Dir = "."
		if out, err := cmd.CombinedOutput(); err != nil {
			panic(fmt.Sprintf("build %s: %v\n%s", pkg, err, out))
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// stubModel is a scripted model.LLM: it answers by inspecting the
// conversation (trigger phrases in the last user text, function
// responses already present) so tests can drive tool flows without
// a live provider.
type stubModel struct {
	mu       sync.Mutex
	Usage    int32
	Failures []error // returned one per call before normal behavior
	Requests []*model.LLMRequest
	calls    int
	// BlockSys, when set, makes GenerateContent block until the
	// caller's context is done whenever the system instruction
	// contains it (used by the in-process subagent timeout test).
	BlockSys string
	// StreamChunks, when set and the caller asked to stream,
	// makes GenerateContent yield one Partial delta per chunk
	// (plus a leading thought part) and then a final aggregated
	// response, mimicking ADK's SSE model shape.
	StreamChunks []string
	// SawStream records whether any call arrived with stream=true.
	SawStream bool
}

func (s *stubModel) Name() string { return "stub-model" }

func (s *stubModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		s.mu.Lock()
		s.Requests = append(s.Requests, req)
		s.calls++
		if len(s.Failures) > 0 {
			err := s.Failures[0]
			s.Failures = s.Failures[1:]
			s.mu.Unlock()
			yield(nil, err)
			return
		}
		if stream {
			s.SawStream = true
		}
		chunks := s.StreamChunks
		s.mu.Unlock()
		if stream && len(chunks) > 0 {
			full := strings.Join(chunks, "")
			if !yield(&model.LLMResponse{Partial: true, Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "SECRET_THOUGHT", Thought: true}}}}, nil) {
				return
			}
			for _, ch := range chunks {
				if !yield(&model.LLMResponse{Partial: true, Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: ch}}}}, nil) {
					return
				}
			}
			yield(&model.LLMResponse{
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{TotalTokenCount: s.usage()},
				TurnComplete:  true,
				Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{Text: "SECRET_THOUGHT", Thought: true},
					{Text: full},
				}},
			}, nil)
			return
		}
		if s.BlockSys != "" && strings.Contains(systemText(req), s.BlockSys) {
			<-ctx.Done()
			yield(nil, ctx.Err())
			return
		}
		resp := s.respond(req)
		yield(resp, nil)
	}
}

func (s *stubModel) respond(req *model.LLMRequest) *model.LLMResponse {
	text, call := s.decide(req)
	resp := &model.LLMResponse{
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{TotalTokenCount: s.usage()},
		TurnComplete:  true,
	}
	if call != nil {
		resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}
	} else {
		resp.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}}
	}
	return resp
}

func (s *stubModel) usage() int32 {
	if s.Usage > 0 {
		return s.Usage
	}
	return 10
}

var callSeq int

func mkCall(name string, args map[string]any) *genai.FunctionCall {
	callSeq++
	return &genai.FunctionCall{ID: fmt.Sprintf("stub-call-%d", callSeq), Name: name, Args: args}
}

func systemText(req *model.LLMRequest) string {
	if req.Config == nil || req.Config.SystemInstruction == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range req.Config.SystemInstruction.Parts {
		b.WriteString(p.Text)
	}
	return b.String()
}

func allText(req *model.LLMRequest) string {
	var b strings.Builder
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			b.WriteString(p.Text)
			if p.FunctionResponse != nil {
				data, _ := json.Marshal(p.FunctionResponse.Response)
				b.Write(data)
			}
			if p.FunctionCall != nil {
				data, _ := json.Marshal(p.FunctionCall.Args)
				b.Write(data)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

// functionResponse finds the first function response whose tool
// name contains substr, considering only contents AFTER the last
// user text message — responses from earlier turns of a long
// thread must not retrigger continuation rules.
func functionResponse(req *model.LLMRequest, substr string) (string, bool) {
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

func lastUserText(req *model.LLMRequest) string {
	for i := len(req.Contents) - 1; i >= 0; i-- {
		c := req.Contents[i]
		if c.Role != genai.RoleUser {
			continue
		}
		var b strings.Builder
		for _, p := range c.Parts {
			b.WriteString(p.Text)
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return ""
}

func toolNameContaining(req *model.LLMRequest, substr string) string {
	for name := range req.Tools {
		if strings.Contains(name, substr) {
			return name
		}
	}
	return ""
}

func (s *stubModel) decide(req *model.LLMRequest) (string, *genai.FunctionCall) {
	all := allText(req)
	sys := systemText(req)

	// Compaction / close summaries (smol role calls).
	if strings.Contains(all, "Summarize this conversation history compactly") {
		return "SUMMARY_TEXT condensed history.", nil
	}
	// Commit message generation (commit role).
	if strings.Contains(all, "Write a single conventional-commit message") {
		return "feat(test): stub commit message", nil
	}
	// Function-response continuations.
	// Deferred catalog flow (v0.2.4): after search_tools, call the
	// loaded catalog_echo only if it is actually declared now.
	if r, ok := functionResponse(req, "catalog_echo"); ok {
		return "CATALOG_DONE " + r, nil
	}
	if _, ok := functionResponse(req, "search_tools"); ok {
		if _, loaded := req.Tools["catalog_echo"]; loaded {
			return "", mkCall("catalog_echo", map[string]any{"text": "hi"})
		}
		return "CATALOG_NOT_LOADED", nil
	}
	if r, ok := functionResponse(req, "use_skill"); ok {
		if strings.Contains(r, "QUOKKA") {
			return "SKILL_APPLIED QUOKKA", nil
		}
		if strings.Contains(r, "Late body") {
			return "LATE_SKILL_APPLIED", nil
		}
		return "SKILL_APPLIED", nil
	}
	if _, ok := functionResponse(req, "echo_marker"); ok {
		return "MCP_RESULT ECHO_MARKER_7", nil
	}
	if _, ok := functionResponse(req, "echo_http"); ok {
		return "MCP_HTTP_RESULT ECHO_HTTP_MARKER", nil
	}
	if r, ok := functionResponse(req, "slowpoke"); ok {
		if strings.Contains(strings.ToLower(r), "timed out") || strings.Contains(strings.ToLower(r), "deadline") {
			return "SLOW_TIMED_OUT", nil
		}
		return "SLOW_TOOL_RETURNED " + r, nil
	}
	if _, ok := functionResponse(req, "goal_complete"); ok {
		return "SUBAGENT_DONE", nil
	}
	if r, ok := functionResponse(req, "plan_get"); ok {
		return "PLAN_IS " + r, nil
	}
	if _, ok := functionResponse(req, "plan_set"); ok {
		return "PLAN_OK", nil
	}
	if _, ok := functionResponse(req, "plan_update"); ok {
		return "PLAN_OK", nil
	}
	if _, ok := functionResponse(req, "worker"); ok {
		return "PARENT_GOT_WORKER", nil
	}
	if r, ok := functionResponse(req, "wtest"); ok {
		return "PROC_RESULT " + r, nil
	}
	if _, ok := functionResponse(req, "write"); ok {
		return "WRITE_DONE", nil
	}
	if r, ok := functionResponse(req, "bash"); ok {
		return "BASH_RESULT " + r, nil
	}
	if r, ok := functionResponse(req, "git_diff"); ok {
		return "DIFF_IS " + r, nil
	}
	if r, ok := functionResponse(req, "memory_search"); ok {
		return "MEM_SEARCH " + r, nil
	}
	if _, ok := functionResponse(req, "memory_store"); ok {
		return "MEM_STORED", nil
	}
	if r, ok := functionResponse(req, "read"); ok {
		return "READ_IS " + r, nil
	}

	// Subagent child behavior: the worker child's instruction is
	// distinctive; it completes its goal then reports.
	if strings.Contains(sys, "worker subagent") {
		if _, ok := functionResponse(req, "goal_complete"); !ok {
			return "", mkCall("goal_complete", map[string]any{"summary": "thing done"})
		}
		return "SUBAGENT_DONE", nil
	}

	// Trigger phrases in the last user message.
	last := lastUserText(req)
	switch {
	case strings.Contains(last, "DEFERRED_FLOW"):
		return "", mkCall("search_tools", map[string]any{"query": "catalog echo"})
	case strings.Contains(last, "USE_SKILL_LATE"):
		return "", mkCall("use_skill", map[string]any{"name": "late-skill"})
	case strings.Contains(last, "USE_SKILL"):
		return "", mkCall("use_skill", map[string]any{"name": "marker-skill"})
	case strings.Contains(last, "USE_MCP_HTTP"):
		if name := toolNameContaining(req, "echo_http"); name != "" {
			return "", mkCall(name, map[string]any{})
		}
		return "NO_MCP_HTTP_TOOL", nil
	case strings.Contains(last, "USE_MCP"):
		if name := toolNameContaining(req, "echo_marker"); name != "" {
			return "", mkCall(name, map[string]any{})
		}
		return "NO_MCP_TOOL", nil
	case strings.Contains(last, "WRITE_FILE"):
		return "", mkCall("write", map[string]any{"path": "note.txt", "content": "hello-agentkit"})
	case strings.HasPrefix(last, "RUN_BASH:"):
		return "", mkCall("bash", map[string]any{"command": strings.TrimSpace(strings.TrimPrefix(last, "RUN_BASH:"))})
	case strings.Contains(last, "MAKE_PLAN"):
		return "", mkCall("plan_set", map[string]any{"steps": []any{
			map[string]any{"title": "step one", "status": "pending"},
			map[string]any{"title": "step two", "status": "pending"},
		}})
	case strings.Contains(last, "GET_PLAN"):
		return "", mkCall("plan_get", map[string]any{})
	case strings.Contains(last, "CALL_WORKER"):
		return "", mkCall("worker", map[string]any{"request": "please do the thing"})
	case strings.Contains(last, "CALL_PROC"):
		return "", mkCall("wtest", map[string]any{"task": "hello-proc"})
	case strings.Contains(last, "CALL_WT"):
		return "", mkCall("wtestwt", map[string]any{"task": "hello-wt"})
	case strings.Contains(last, "CALL_SLOW"):
		return "", mkCall("slowpoke", map[string]any{"request": "do the slow thing"})
	case strings.Contains(last, "GIT_DIFF"):
		return "", mkCall("git_diff", map[string]any{})
	case strings.Contains(last, "MEM_STORE"):
		return "", mkCall("memory_store", map[string]any{"layer": "facts", "text": "the sky is blue"})
	case strings.Contains(last, "MEM_SEARCH"):
		return "", mkCall("memory_search", map[string]any{"query": "sky"})
	case strings.Contains(last, "READ_NOTE"):
		return "", mkCall("read", map[string]any{"path": "note.txt"})
	}

	reply := "STUB_REPLY"
	if strings.Contains(sys, "ALPHA_PERSONA") {
		reply += " from ALPHA"
	}
	if strings.Contains(sys, "BETA_PERSONA") {
		reply += " from BETA"
	}
	return reply, nil
}

// --- test helpers ---

// copyFixtureRoot copies testdata/agents-root into a temp dir and
// returns the root path.
func copyFixtureRoot(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "root")
	src := "testdata/agents-root"
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// writeMCPJSON installs an mcp.json in root pointing at the test
// echomcp binary, plus one deliberately broken server.
func writeMCPJSON(t *testing.T, root string) {
	t.Helper()
	writeMCPConfig(t, root, map[string]any{
		"echo": map[string]any{
			"type":    "stdio",
			"command": filepath.Join(testBinDir, "echomcp"),
		},
		"broken": map[string]any{
			"type":    "stdio",
			"command": filepath.Join(testBinDir, "does-not-exist-binary"),
		},
	})
}

// writeMCPConfig installs an mcp.json in root with the given
// mcpServers entries.
func writeMCPConfig(t *testing.T, root string, servers map[string]any) {
	t.Helper()
	cfg := map[string]any{"mcpServers": servers}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(root, "mcp.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// freePort returns an unused localhost TCP port.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startEchoHTTP starts the echohttp fixture binary on a free port,
// requiring the given Bearer token, and returns its MCP endpoint
// URL plus a stop function.
func startEchoHTTP(t *testing.T, token string) (string, func()) {
	t.Helper()
	port := freePort(t)
	cmd := exec.Command(filepath.Join(testBinDir, "echohttp"),
		"-addr", "127.0.0.1:"+strconv.Itoa(port), "-token", token)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "READY ") {
				ready <- strings.TrimSpace(strings.TrimPrefix(sc.Text(), "READY "))
				return
			}
		}
	}()
	select {
	case url := <-ready:
		return "http://" + url, func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("echohttp did not become ready in 10s: %s", stderr.String())
		return "", nil
	}
}

// mutateConfig edits root/config.json through fn.
func mutateConfig(t *testing.T, root string, fn func(map[string]any)) {
	t.Helper()
	p := filepath.Join(root, "config.json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	fn(m)
	out, _ := json.Marshal(m)
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// newStubKit builds a Kit over root whose models are the stub.
func newStubKit(t *testing.T, root string, stub *stubModel, extra func(*agentkit.Config)) (*agentkit.Kit, *[]agentkit.Event) {
	t.Helper()
	var events []agentkit.Event
	cfg := agentkit.Config{
		Root: root,
		LLMFactory: func(ctx context.Context, provider agentkit.Provider, modelName string) (model.LLM, error) {
			return stub, nil
		},
		OnEvent: func(ev agentkit.Event) { events = append(events, ev) },
	}
	if extra != nil {
		extra(&cfg)
	}
	kit, err := agentkit.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kit.Close() })
	return kit, &events
}

// runCollect drains one run, returning its events and final error.
func runCollect(t *testing.T, a *agentkit.Agent, req agentkit.RunRequest) ([]agentkit.Event, error) {
	t.Helper()
	var out []agentkit.Event
	var finalErr error
	for ev, err := range a.Run(context.Background(), req) {
		out = append(out, ev)
		if err != nil {
			finalErr = err
		}
	}
	return out, finalErr
}

// finalText concatenates TEXT_MESSAGE_CONTENT of a run.
func finalText(events []agentkit.Event) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == agentkit.EventTextContent {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func mustAgent(t *testing.T, kit *agentkit.Kit, name string) *agentkit.Agent {
	t.Helper()
	a, ok := kit.Agent(name)
	if !ok {
		t.Fatalf("agent %q not found", name)
	}
	return a
}
