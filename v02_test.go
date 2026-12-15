package agentkit_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/choirulanwar/agentkit"
	"github.com/choirulanwar/agentkit/memorypack"
	"github.com/choirulanwar/agentkit/team"
)

// mapSource is an in-memory AgentSource standing in for a host
// database: definitions keyed by owner scope + id.
type mapSource struct {
	defs map[string]*agentkit.AgentDef // scope + "/" + id
}

func (s *mapSource) AgentFor(ctx context.Context, scope, id string) (*agentkit.AgentDef, error) {
	def, ok := s.defs[scope+"/"+id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", agentkit.ErrAgentNotFound, id)
	}
	cp := *def
	return &cp, nil
}

func (s *mapSource) AgentsFor(ctx context.Context, scope string) ([]*agentkit.AgentDef, error) {
	var out []*agentkit.AgentDef
	for key, def := range s.defs {
		if strings.HasPrefix(key, scope+"/") {
			cp := *def
			out = append(out, &cp)
		}
	}
	return out, nil
}

func sourceKit(t *testing.T, root string, stub *stubModel, src *mapSource, extra func(*agentkit.Config)) *agentkit.Kit {
	t.Helper()
	kit, _ := newStubKit(t, root, stub, func(cfg *agentkit.Config) {
		cfg.AgentSource = src
		if extra != nil {
			extra(cfg)
		}
	})
	return kit
}

// v0.2: a host-supplied agent resolves per owner scope, runs with
// its own instructions, is invisible to other scopes, and lists
// alongside file agents. File agents keep resolving for any scope.
func TestAgentSourceResolution(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"owner-1/custom-1": {
			ID: "custom-1", OwnerScope: "owner-1", Name: "Custom",
			Description: "host agent", Body: "ALPHA_PERSONA custom instructions",
		},
	}}
	kit := sourceKit(t, root, stub, src, nil)

	a, err := kit.AgentFor(context.Background(), "owner-1", "custom-1")
	if err != nil {
		t.Fatalf("AgentFor owner: %v", err)
	}
	events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "owner-1", ThreadID: "t1", Message: "hello"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "STUB_REPLY from ALPHA") {
		t.Fatalf("custom instructions not in effect: %q", got)
	}

	if _, err := kit.AgentFor(context.Background(), "owner-2", "custom-1"); !errors.Is(err, agentkit.ErrAgentNotFound) {
		t.Fatalf("other scope must not resolve the agent, err=%v", err)
	}
	if _, err := kit.AgentFor(context.Background(), "owner-1", "nope"); !errors.Is(err, agentkit.ErrAgentNotFound) {
		t.Fatalf("unknown id err=%v", err)
	}
	// File agent still resolves for any scope (v0.1).
	if _, err := kit.AgentFor(context.Background(), "anyone", "alpha"); err != nil {
		t.Fatalf("file agent resolve: %v", err)
	}

	infos, err := kit.AgentsFor(context.Background(), "owner-1")
	if err != nil {
		t.Fatalf("AgentsFor: %v", err)
	}
	found := false
	for _, info := range infos {
		if info.ID == "custom-1" && info.OwnerScope == "owner-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("AgentsFor missing custom agent: %+v", infos)
	}
}

// v0.2: a definition whose OwnerScope disagrees with the lookup
// scope is rejected even if the source returns it.
func TestAgentSourceOwnerMismatchRejected(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"owner-2/custom-1": {ID: "custom-1", OwnerScope: "owner-1", Name: "Custom", Body: "x"},
	}}
	kit := sourceKit(t, root, stub, src, nil)
	if _, err := kit.AgentFor(context.Background(), "owner-2", "custom-1"); !errors.Is(err, agentkit.ErrAgentNotFound) {
		t.Fatalf("owner mismatch must be rejected, err=%v", err)
	}
}

func hostEchoTool(t *testing.T) tool.Tool {
	t.Helper()
	tl, err := functiontool.New(functiontool.Config{
		Name: "host_echo", Description: "host-provided echo",
	}, func(ctx agent.Context, args struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tl
}

func offeredTools(stub *stubModel) map[string]bool {
	out := map[string]bool{}
	for _, req := range stub.Requests {
		for name := range req.Tools {
			out[name] = true
		}
	}
	return out
}

// v0.2: ToolPolicy allowlist is enforced at assembly across core
// tools, host ExtraTools and MCP tools; an empty allowlist means
// no tools; nil policy keeps v0.1 behavior.
func TestToolPolicyAllowlistEnforced(t *testing.T) {
	root := copyFixtureRoot(t)
	writeMCPJSON(t, root)

	run := func(t *testing.T, policy *agentkit.ToolPolicy) map[string]bool {
		stub := &stubModel{}
		src := &mapSource{defs: map[string]*agentkit.AgentDef{
			"o/a1": {ID: "a1", OwnerScope: "o", Name: "A1", Body: "plain", ToolPolicy: policy},
		}}
		kit := sourceKit(t, root, stub, src, func(cfg *agentkit.Config) {
			cfg.ExtraTools = []tool.Tool{hostEchoTool(t)}
		})
		a, err := kit.AgentFor(context.Background(), "o", "a1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Message: "hello"}); err != nil {
			t.Fatalf("run: %v", err)
		}
		return offeredTools(stub)
	}

	// Nil policy: everything offered (core + extra + MCP).
	all := run(t, nil)
	for _, want := range []string{"write", "bash", "host_echo"} {
		if !all[want] {
			t.Fatalf("nil policy must offer %q, offered=%v", want, all)
		}
	}
	mcpOffered := false
	for name := range all {
		if strings.Contains(name, "echo_marker") {
			mcpOffered = true
		}
	}
	if !mcpOffered {
		t.Fatalf("nil policy must offer MCP echo tool, offered=%v", all)
	}

	// Allowlist with one core tool: nothing else, incl. extra+MCP.
	only := run(t, &agentkit.ToolPolicy{Allow: []string{"plan_set"}})
	if !only["plan_set"] {
		t.Fatalf("allowlisted plan_set missing: %v", only)
	}
	for _, banned := range []string{"write", "bash", "host_echo", "use_skill"} {
		if only[banned] {
			t.Fatalf("allowlist leaked %q: %v", banned, only)
		}
	}
	for name := range only {
		if strings.Contains(name, "echo_marker") {
			t.Fatalf("allowlist leaked MCP tool %q", name)
		}
	}

	// Empty non-nil allowlist: no tools at all.
	none := run(t, &agentkit.ToolPolicy{Allow: []string{}})
	if len(none) != 0 {
		t.Fatalf("empty allowlist must offer no tools, offered=%v", none)
	}

	// Policy with nil Allow: unrestricted, approval-only policy.
	unrestricted := run(t, &agentkit.ToolPolicy{RequireApproval: []string{"write"}})
	if !unrestricted["write"] || !unrestricted["host_echo"] {
		t.Fatalf("nil Allow must be unrestricted: %v", unrestricted)
	}
}

// v0.2: ToolPolicy.RequireApproval routes through the existing
// HITL confirmation flow, without any config.json requirement.
func TestToolPolicyApprovalGate(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"o/a1": {
			ID: "a1", OwnerScope: "o", Name: "A1", Body: "plain",
			ToolPolicy: &agentkit.ToolPolicy{RequireApproval: []string{"write"}},
		},
	}}
	kit := sourceKit(t, root, stub, src, nil)
	a, err := kit.AgentFor(context.Background(), "o", "a1")
	if err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(root, "workspaces", agentkit.ScopeHash("o"), "note.txt")

	events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Message: "WRITE_FILE"})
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
		t.Fatalf("expected INTERRUPT from policy approval, got %+v", events)
	}
	if _, err := os.Stat(note); !os.IsNotExist(err) {
		t.Fatal("file written before approval")
	}

	events, err = runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: true}}})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "WRITE_DONE") {
		t.Fatalf("approved write did not complete: %q", got)
	}
}

// v0.2: AgentDef.Model pins the model name on the role's provider.
func TestAgentDefModelPin(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"o/a1": {ID: "a1", OwnerScope: "o", Name: "A1", Body: "plain", Model: "pinned-model-x"},
	}}
	kit := sourceKit(t, root, stub, src, nil)
	a, err := kit.AgentFor(context.Background(), "o", "a1")
	if err != nil {
		t.Fatal(err)
	}
	events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Message: "hello"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	_ = events
	// The stub saw the pinned model name on the request.
	found := false
	for _, req := range stub.Requests {
		if req.Model == "pinned-model-x" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pinned model not used; requests=%d", len(stub.Requests))
	}
}

// v0.2: the AG-UI handler serves host-supplied agents selected by
// X-Agentkit-Agent + X-Agentkit-Scope, and refuses other scopes.
func TestHandlerServesSourceAgent(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"owner-9/host-agent-9": {
			ID: "host-agent-9", OwnerScope: "owner-9", Name: "Hosty",
			Body: "BETA_PERSONA host instructions",
		},
	}}
	kit := sourceKit(t, root, stub, src, nil)
	mux := http.NewServeMux()
	mux.Handle("/agui/", kit.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	post := func(scope string) (int, string) {
		body := `{"threadId":"web-t9","runId":"web-r9","messages":[{"id":"m1","role":"user","content":"hello"}]}`
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/agui/run_sse", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Agentkit-Agent", "host-agent-9")
		req.Header.Set("X-Agentkit-Scope", scope)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	code, stream := post("owner-9")
	if code != http.StatusOK || !strings.Contains(stream, "STUB_REPLY from BETA") {
		t.Fatalf("owner run: code=%d stream=%s", code, stream)
	}
	code, _ = post("owner-other")
	if code != http.StatusNotFound {
		t.Fatalf("other scope must 404, got %d", code)
	}
}

// hostMemory is a host-backed memory store (plain Memory, no
// ScopedMemory) proving ToolsFor isolation filtering.
type hostMemory struct {
	entries []memorypack.Entry
}

func (m *hostMemory) Store(ctx context.Context, e memorypack.Entry) (memorypack.Entry, error) {
	e.ID = fmt.Sprintf("h-%d", len(m.entries)+1)
	m.entries = append(m.entries, e)
	return e, nil
}
func (m *hostMemory) Search(ctx context.Context, query string, limit int) ([]memorypack.Entry, error) {
	var out []memorypack.Entry
	for _, e := range m.entries {
		if strings.Contains(strings.ToLower(e.Text), strings.ToLower(query)) {
			out = append(out, e)
		}
	}
	return out, nil
}
func (m *hostMemory) List(ctx context.Context, layer string) ([]memorypack.Entry, error) {
	return m.entries, nil
}

// v0.2: Config.MemoryStore backs the memory tools, stamped and
// filtered per agent+owner.
func TestHostMemoryStoreScoped(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	mem := &hostMemory{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"o/a1": {ID: "a1", OwnerScope: "o", Name: "A1", Body: "plain"},
		"o/a2": {ID: "a2", OwnerScope: "o", Name: "A2", Body: "plain"},
	}}
	kit := sourceKit(t, root, stub, src, func(cfg *agentkit.Config) {
		cfg.MemoryStore = mem
	})
	a1, err := kit.AgentFor(context.Background(), "o", "a1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runCollect(t, a1, agentkit.RunRequest{ScopeID: "o", ThreadID: "t1", Message: "MEM_STORE"}); err != nil {
		t.Fatalf("store run: %v", err)
	}
	if len(mem.entries) != 1 {
		t.Fatalf("host store entries=%d", len(mem.entries))
	}
	if mem.entries[0].OwnerScope != "o" || mem.entries[0].AgentID != "a1" {
		t.Fatalf("entry not stamped with scope: %+v", mem.entries[0])
	}

	// a2 must not see a1's memory; a1 must.
	a2, err := kit.AgentFor(context.Background(), "o", "a2")
	if err != nil {
		t.Fatal(err)
	}
	events, err := runCollect(t, a2, agentkit.RunRequest{ScopeID: "o", ThreadID: "t2", Message: "MEM_SEARCH"})
	if err != nil {
		t.Fatalf("search run: %v", err)
	}
	if got := finalText(events); strings.Contains(got, "the sky is blue") {
		t.Fatalf("a2 leaked a1 memory: %q", got)
	}
	events, err = runCollect(t, a1, agentkit.RunRequest{ScopeID: "o", ThreadID: "t1", Message: "MEM_SEARCH"})
	if err != nil {
		t.Fatalf("search run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "the sky is blue") {
		t.Fatalf("a1 cannot see own memory: %q", got)
	}
}

// v0.2: Kit.TeamRunner drives a room of host agents end to end.
func TestTeamRunnerAdapter(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"o/w1": {ID: "w1", OwnerScope: "o", Name: "Writer", Body: "ALPHA_PERSONA writer"},
		"o/e1": {ID: "e1", OwnerScope: "o", Name: "Editor", Body: "BETA_PERSONA editor"},
	}}
	kit := sourceKit(t, root, stub, src, nil)
	store := team.NewMemoryStore()
	store.AddRoom(team.Room{
		ID: "room-1", OwnerScope: "o", MaxTurns: 4,
		Members: []team.Member{
			{AgentID: "w1", Name: "Writer", Coordinator: true},
			{AgentID: "e1", Name: "Editor"},
		},
	})
	engine := &team.Engine{Store: store, Runner: kit.TeamRunner()}
	msgs, err := engine.Run(context.Background(), "room-1", "@Editor please review")
	if err != nil {
		t.Fatalf("team run: %v", err)
	}
	if len(msgs) != 2 || msgs[1].Author != "Editor" {
		t.Fatalf("expected user+Editor reply, got %+v", msgs)
	}
	if !strings.Contains(msgs[1].Text, "from BETA") {
		t.Fatalf("editor persona not in effect: %q", msgs[1].Text)
	}
}
