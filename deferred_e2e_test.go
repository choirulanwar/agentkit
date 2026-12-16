package agentkit_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/choirulanwar/agentkit"
)

// deferredKit builds a kit whose catalog holds a core schedule
// tool, a searchable catalog_echo (counting executions) and an
// unrelated catalog tool, for the given agent policy.
func deferredKit(t *testing.T, policy *agentkit.ToolPolicy, echoCalls *atomic.Int32) (*agentkit.Kit, *stubModel) {
	t.Helper()
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	src := &mapSource{defs: map[string]*agentkit.AgentDef{
		"o/a1": {ID: "a1", OwnerScope: "o", Name: "A1", Body: "plain", ToolPolicy: policy},
	}}
	mk := func(name, desc string, fn func() map[string]any) tool.Tool {
		tl, err := functiontool.New(functiontool.Config{Name: name, Description: desc},
			func(ctx agent.Context, args struct {
				Text string `json:"text,omitempty"`
			}) (map[string]any, error) {
				return fn(), nil
			})
		if err != nil {
			t.Fatal(err)
		}
		return tl
	}
	kit := sourceKit(t, root, stub, src, func(cfg *agentkit.Config) {
		cfg.ExtraTools = []tool.Tool{
			mk("plain_extra", "always-loaded host extra", func() map[string]any { return map[string]any{"ok": true} }),
		}
		cfg.DeferredTools = []tool.Tool{
			mk("schedule_task", "Schedule a task for later", func() map[string]any { return map[string]any{"ok": true} }),
			mk("catalog_echo", "Echo text from the catalog", func() map[string]any {
				echoCalls.Add(1)
				return map[string]any{"echo": "CATALOG_ECHO_RAN"}
			}),
			mk("unrelated_capability", "Does something else entirely", func() map[string]any { return map[string]any{"ok": true} }),
		}
		cfg.DeferredCore = []string{"schedule_task"}
		cfg.ExtraInstruction = agentkit.DeferredToolsGuidance
	})
	return kit, stub
}

func requestTools(stub *stubModel, idx int) map[string]bool {
	out := map[string]bool{}
	if idx < len(stub.Requests) {
		for name := range stub.Requests[idx].Tools {
			out[name] = true
		}
	}
	return out
}

// v0.2.4 end to end: the first model step sees meta + core +
// always-loaded extra only (no catalog tools); search_tools loads
// catalog_echo, which is declared on the next step and callable
// directly; a second thread starts unloaded again; the same
// thread keeps its loaded set across runs.
func TestDeferredCatalogEndToEnd(t *testing.T) {
	var echoCalls atomic.Int32
	kit, stub := deferredKit(t, nil, &echoCalls)
	a, err := kit.AgentFor(context.Background(), "o", "a1")
	if err != nil {
		t.Fatal(err)
	}

	events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t1", Message: "DEFERRED_FLOW"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "CATALOG_DONE") || !strings.Contains(got, "CATALOG_ECHO_RAN") {
		t.Fatalf("deferred flow did not complete: %q", got)
	}
	if echoCalls.Load() != 1 {
		t.Fatalf("catalog_echo executed %d times, want 1", echoCalls.Load())
	}

	first := requestTools(stub, 0)
	for _, want := range []string{agentkit.SearchToolsName, agentkit.DescribeToolName, "schedule_task", "plain_extra"} {
		if !first[want] {
			t.Fatalf("first step missing %q: %v", want, first)
		}
	}
	for _, banned := range []string{"catalog_echo", "unrelated_capability"} {
		if first[banned] {
			t.Fatalf("first step leaked deferred %q: %v", banned, first)
		}
	}
	// A later step in the same run declares the loaded tool.
	loadedSeen := false
	for i := 1; i < len(stub.Requests); i++ {
		if requestTools(stub, i)["catalog_echo"] {
			loadedSeen = true
		}
		if requestTools(stub, i)["unrelated_capability"] {
			t.Fatal("unmatched unrelated_capability was loaded")
		}
	}
	if !loadedSeen {
		t.Fatal("catalog_echo never declared after search")
	}

	// Same thread, new run: loaded set persists.
	before := len(stub.Requests)
	if _, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t1", Message: "hello again"}); err != nil {
		t.Fatal(err)
	}
	if !requestTools(stub, before)["catalog_echo"] {
		t.Fatal("loaded tool not retained across runs in same thread")
	}

	// New thread: starts from meta+core again.
	before = len(stub.Requests)
	if _, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t2", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	fresh := requestTools(stub, before)
	if fresh["catalog_echo"] {
		t.Fatalf("loaded tool leaked into new thread: %v", fresh)
	}
	if !fresh[agentkit.SearchToolsName] || !fresh["schedule_task"] {
		t.Fatalf("new thread missing meta/core: %v", fresh)
	}
}

// v0.2.4: an approval-gated catalog tool is still confirmation-
// gated when called after loading — search loads it without
// approval, execution waits for the HITL resume.
func TestDeferredApprovalGateAfterLoad(t *testing.T) {
	var echoCalls atomic.Int32
	policy := &agentkit.ToolPolicy{RequireApproval: []string{"catalog_echo"}}
	kit, _ := deferredKit(t, policy, &echoCalls)
	a, err := kit.AgentFor(context.Background(), "o", "a1")
	if err != nil {
		t.Fatal(err)
	}

	events, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Message: "DEFERRED_FLOW"})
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
		t.Fatalf("expected INTERRUPT from approval gate, got %+v", events)
	}
	if echoCalls.Load() != 0 {
		t.Fatal("approval-gated catalog tool executed before approval")
	}

	events, err = runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Resume: []agentkit.ResumeDecision{{Confirmed: true}}})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := finalText(events); !strings.Contains(got, "CATALOG_DONE") {
		t.Fatalf("approved catalog call did not complete: %q", got)
	}
	if echoCalls.Load() != 1 {
		t.Fatalf("catalog_echo executed %d times after approval, want 1", echoCalls.Load())
	}
}

// v0.2.4 back-compat: without DeferredTools there are no meta
// tools and ExtraTools are offered as in v0.2.3, even when
// DeferredCore is set.
func TestNoDeferredToolsBackCompat(t *testing.T) {
	root := copyFixtureRoot(t)
	stub := &stubModel{}
	kit, _ := newStubKit(t, root, stub, func(cfg *agentkit.Config) {
		cfg.ExtraTools = []tool.Tool{hostEchoTool(t)}
		cfg.DeferredCore = []string{"host_echo"}
	})
	a := mustAgent(t, kit, "alpha")
	if _, err := runCollect(t, a, agentkit.RunRequest{ScopeID: "o", ThreadID: "t", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	offered := offeredTools(stub)
	if !offered["host_echo"] || !offered["write"] {
		t.Fatalf("v0.2.3 offer changed: %v", offered)
	}
	if offered[agentkit.SearchToolsName] || offered[agentkit.DescribeToolName] {
		t.Fatalf("meta tools offered without DeferredTools: %v", offered)
	}
}
