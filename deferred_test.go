package agentkit

import (
	"context"
	"io"
	"iter"
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// fakeReadonlyContext is a minimal agent.ReadonlyContext carrying
// just the session triple the deferred catalog keys on.
type fakeReadonlyContext struct {
	context.Context
	app, user, sess string
}

func (f fakeReadonlyContext) UserContent() *genai.Content          { return nil }
func (f fakeReadonlyContext) InvocationID() string                 { return "inv" }
func (f fakeReadonlyContext) AgentName() string                    { return f.app }
func (f fakeReadonlyContext) ReadonlyState() session.ReadonlyState { return nil }
func (f fakeReadonlyContext) UserID() string                       { return f.user }
func (f fakeReadonlyContext) AppName() string                      { return f.app }
func (f fakeReadonlyContext) SessionID() string                    { return f.sess }
func (f fakeReadonlyContext) Branch() string                       { return "" }

func rc(app, user, sess string) fakeReadonlyContext {
	return fakeReadonlyContext{Context: context.Background(), app: app, user: user, sess: sess}
}

func catalogTool(t *testing.T, name, desc, group string) tool.Tool {
	t.Helper()
	tl, err := functiontool.New(functiontool.Config{Name: name, Description: desc},
		func(ctx agent.Context, args struct {
			ProductID string `json:"product_id"`
			Count     int    `json:"count,omitempty"`
		}) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if group != "" {
		return WithToolGroup(tl, group)
	}
	return tl
}

func testCatalog(t *testing.T, policy *ToolPolicy, extra, deferred []tool.Tool, core []string) (*deferredCatalog, []tool.Tool) {
	t.Helper()
	kit := &Kit{cfg: Config{ExtraTools: extra, DeferredTools: deferred, DeferredCore: core}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	def := &AgentDef{ID: "a1", OwnerScope: "o", Name: "A1", ToolPolicy: policy}
	cat, alwaysExtra, err := kit.buildDeferredCatalog(def, []string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	return cat, alwaysExtra
}

func offeredNames(t *testing.T, cat *deferredCatalog, ctx agent.ReadonlyContext) []string {
	t.Helper()
	tools, err := deferredToolset{cat: cat}.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	return names
}

func hasName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// v0.2.4: initial offer is meta + core only; search loads matches
// for that session only; describe loads and returns the schema.
func TestDeferredInitialOfferSearchAndDescribe(t *testing.T) {
	deferred := []tool.Tool{
		catalogTool(t, "schedule_task", "Schedule a task for later", "schedule"),
		catalogTool(t, "product_search", "Search products by keyword", "products"),
		catalogTool(t, "product_detail", "Get full product detail", "products"),
		catalogTool(t, "video_render", "Render a video from a script", "media"),
	}
	cat, alwaysExtra := testCatalog(t, nil, nil, deferred, []string{"schedule_task"})
	if len(alwaysExtra) != 0 {
		t.Fatalf("alwaysExtra = %v, want none", alwaysExtra)
	}

	s1 := rc("a1", "scope1", "thread1")
	s2 := rc("a1", "scope1", "thread2")
	initial := offeredNames(t, cat, s1)
	for _, want := range []string{SearchToolsName, DescribeToolName, "schedule_task"} {
		if !hasName(initial, want) {
			t.Fatalf("initial offer missing %q: %v", want, initial)
		}
	}
	for _, banned := range []string{"product_search", "product_detail", "video_render"} {
		if hasName(initial, banned) {
			t.Fatalf("initial offer leaked deferred %q: %v", banned, initial)
		}
	}
	if len(initial) != 3 {
		t.Fatalf("initial offer = %v, want exactly meta+core", initial)
	}

	// Search loads matches for session 1 only.
	res := cat.search(cat.sessionKey(s1), "product", 0)
	loaded, _ := res["loaded"].([]string)
	if len(loaded) != 2 || !hasName(loaded, "product_search") || !hasName(loaded, "product_detail") {
		t.Fatalf("search loaded = %v (res=%v)", loaded, res)
	}
	after := offeredNames(t, cat, s1)
	if !hasName(after, "product_search") || !hasName(after, "product_detail") {
		t.Fatalf("loaded tools not offered to session 1: %v", after)
	}
	if hasName(after, "video_render") {
		t.Fatalf("unmatched tool offered: %v", after)
	}
	other := offeredNames(t, cat, s2)
	if hasName(other, "product_search") || hasName(other, "product_detail") {
		t.Fatalf("loaded tools leaked to session 2: %v", other)
	}
	// Different scope, same thread id: still isolated.
	s3 := rc("a1", "scope2", "thread1")
	if hasName(offeredNames(t, cat, s3), "product_search") {
		t.Fatal("loaded tools leaked across scopes")
	}

	// Describe loads + returns schema, for session 2.
	d := cat.describe(cat.sessionKey(s2), "video_render")
	if d["loaded"] != true || d["group"] != "media" {
		t.Fatalf("describe = %v", d)
	}
	schema, ok := d["input_schema"].(map[string]any)
	if !ok {
		t.Fatalf("describe input_schema = %T %v, want object", d["input_schema"], d["input_schema"])
	}
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["product_id"]; !ok {
		t.Fatalf("schema missing product_id property: %v", schema)
	}
	if !hasName(offeredNames(t, cat, s2), "video_render") {
		t.Fatal("described tool not offered to session 2")
	}
	if hasName(offeredNames(t, cat, s1), "video_render") {
		t.Fatal("described tool leaked to session 1")
	}

	// Describe of a core tool returns schema, already loaded.
	dc := cat.describe(cat.sessionKey(s1), "schedule_task")
	if dc["loaded"] != true || dc["input_schema"] == nil {
		t.Fatalf("describe core = %v", dc)
	}
	// Describe of an always-loaded built-in: clear already-loaded note.
	db := cat.describe(cat.sessionKey(s1), "read")
	if db["loaded"] != true || db["error"] != nil {
		t.Fatalf("describe builtin = %v", db)
	}
	// Unknown name: clear error result, no panic.
	du := cat.describe(cat.sessionKey(s1), "no_such_tool")
	if msg, _ := du["error"].(string); !strings.Contains(msg, "no_such_tool") {
		t.Fatalf("describe unknown = %v", du)
	}
}

// v0.2.4: ToolPolicy allowlist makes a catalog tool invisible to
// search, describe and the offer — even when named in
// DeferredCore. Meta tools stay offered over the filtered catalog.
func TestDeferredPolicyBlockedInvisible(t *testing.T) {
	deferred := []tool.Tool{
		catalogTool(t, "product_search", "Search products by keyword", "products"),
		catalogTool(t, "admin_delete", "Delete products permanently", "products"),
		catalogTool(t, "schedule_task", "Schedule a task", "schedule"),
	}
	policy := &ToolPolicy{Allow: []string{"product_search", "schedule_task"}}
	cat, _ := testCatalog(t, policy, nil, deferred, []string{"schedule_task", "admin_delete"})

	s1 := rc("a1", "scope1", "thread1")
	initial := offeredNames(t, cat, s1)
	if hasName(initial, "admin_delete") {
		t.Fatalf("blocked core tool offered: %v", initial)
	}
	if !hasName(initial, SearchToolsName) || !hasName(initial, "schedule_task") {
		t.Fatalf("meta/core missing under allowlist: %v", initial)
	}

	res := cat.search(cat.sessionKey(s1), "delete products", 0)
	for _, name := range res["loaded"].([]string) {
		if name == "admin_delete" {
			t.Fatalf("blocked tool loaded via search: %v", res)
		}
	}
	if hasName(offeredNames(t, cat, s1), "admin_delete") {
		t.Fatal("blocked tool offered after search")
	}

	d := cat.describe(cat.sessionKey(s1), "admin_delete")
	if msg, _ := d["error"].(string); !strings.Contains(msg, "admin_delete") {
		t.Fatalf("describe blocked = %v, want error result", d)
	}
	if hasName(offeredNames(t, cat, s1), "admin_delete") {
		t.Fatal("blocked tool offered after describe")
	}

	// Empty allowlist: empty catalog, meta tools only, search finds
	// nothing and describe errors.
	emptyCat, _ := testCatalog(t, &ToolPolicy{Allow: []string{}}, nil, deferred, []string{"schedule_task"})
	names := offeredNames(t, emptyCat, s1)
	if len(names) != 2 || !hasName(names, SearchToolsName) || !hasName(names, DescribeToolName) {
		t.Fatalf("empty allowlist offer = %v, want meta only", names)
	}
	if res := emptyCat.search(emptyCat.sessionKey(s1), "product", 0); res["total_matches"] != 0 {
		t.Fatalf("empty catalog search = %v", res)
	}
}

// v0.2.4: empty query is an overview (group counts + preview) and
// loads nothing.
func TestDeferredEmptyQueryOverview(t *testing.T) {
	deferred := []tool.Tool{
		catalogTool(t, "schedule_task", "Schedule a task", "schedule"),
		catalogTool(t, "product_search", "Search products", "products"),
		catalogTool(t, "product_detail", "Product detail", "products"),
		catalogTool(t, "plain_tool", "No group here", ""),
	}
	cat, _ := testCatalog(t, nil, nil, deferred, []string{"schedule_task"})
	s1 := rc("a1", "scope1", "thread1")

	res := cat.search(cat.sessionKey(s1), "  ", 0)
	if res["total_tools"] != 4 {
		t.Fatalf("overview total_tools = %v", res)
	}
	if loaded := res["loaded"].([]string); len(loaded) != 0 {
		t.Fatalf("overview loaded %v, want nothing", loaded)
	}
	groups, _ := res["groups"].([]map[string]any)
	counts := map[string]int{}
	for _, g := range groups {
		counts[g["group"].(string)] = g["count"].(int)
	}
	if counts["products"] != 2 || counts["schedule"] != 1 || counts["general"] != 1 {
		t.Fatalf("overview group counts = %v", counts)
	}
	if core, _ := res["core_tools"].([]string); len(core) != 1 || core[0] != "schedule_task" {
		t.Fatalf("overview core_tools = %v", res["core_tools"])
	}
	// Preview excludes core, carries raw group ("" for ungrouped).
	preview, _ := res["tools"].([]map[string]any)
	if len(preview) != 3 {
		t.Fatalf("overview preview = %v", preview)
	}
	for _, p := range preview {
		if p["name"] == "schedule_task" {
			t.Fatal("core tool in overview preview")
		}
		if p["name"] == "plain_tool" && p["group"] != "" {
			t.Fatalf("ungrouped preview group = %v, want empty", p["group"])
		}
	}
	// Nothing loaded into the session.
	if names := offeredNames(t, cat, s1); len(names) != 3 {
		t.Fatalf("offer after overview = %v, want meta+core only", names)
	}
}

// v0.2.4: matching is deterministic (score desc, name asc)
// regardless of catalog input order, and limit caps both the
// returned and loaded sets.
func TestDeferredDeterministicMatchingAndLimit(t *testing.T) {
	mk := func() []tool.Tool {
		return []tool.Tool{
			catalogTool(t, "zeta_product", "product thing", ""),
			catalogTool(t, "alpha_product", "product thing", ""),
			catalogTool(t, "product_search", "search the catalog", ""),
			catalogTool(t, "unrelated", "nothing alike", ""),
		}
	}
	cat1, _ := testCatalog(t, nil, nil, mk(), nil)
	reversed := mk()
	for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
		reversed[i], reversed[j] = reversed[j], reversed[i]
	}
	cat2, _ := testCatalog(t, nil, nil, reversed, nil)

	s1 := rc("a1", "scope1", "thread1")
	r1 := cat1.search(cat1.sessionKey(s1), "product", 0)["loaded"].([]string)
	r2 := cat2.search(cat2.sessionKey(s1), "product", 0)["loaded"].([]string)
	if strings.Join(r1, ",") != strings.Join(r2, ",") {
		t.Fatalf("order depends on input order: %v vs %v", r1, r2)
	}
	// The two *_product tools also mention "product" in their
	// description, outscoring product_search (name hit only);
	// they tie with each other and fall back to name ascending.
	want := "alpha_product,zeta_product,product_search"
	if strings.Join(r1, ",") != want {
		t.Fatalf("ranking = %v, want %s", r1, want)
	}

	// Limit caps returned + loaded; total_matches reports the rest.
	cat3, _ := testCatalog(t, nil, nil, mk(), nil)
	res := cat3.search(cat3.sessionKey(s1), "product", 1)
	if res["total_matches"] != 3 {
		t.Fatalf("total_matches = %v, want 3", res["total_matches"])
	}
	if loaded := res["loaded"].([]string); len(loaded) != 1 || loaded[0] != "alpha_product" {
		t.Fatalf("limited loaded = %v", loaded)
	}
	if hasName(offeredNames(t, cat3, s1), "zeta_product") {
		t.Fatal("tool beyond limit was loaded")
	}
	// Oversized limit clamps to maxSearchLimit, not an error.
	res = cat3.search(cat3.sessionKey(s1), "product", 1000)
	if loaded := res["loaded"].([]string); len(loaded) != 3 {
		t.Fatalf("clamped-limit loaded = %v", loaded)
	}
}

// v0.2.4: ExtraTools partitioning — plain extras stay
// always-loaded, extras named in DeferredCore stay always-loaded,
// extras also in DeferredTools are deferred (never duplicated),
// and a core name that only exists as an ExtraTool resolves.
func TestDeferredExtraToolsPartition(t *testing.T) {
	extra := []tool.Tool{
		catalogTool(t, "plain_extra", "always loaded extra", ""),
		catalogTool(t, "core_extra", "core via extra only", ""),
		catalogTool(t, "shared_tool", "in both lists", ""),
		catalogTool(t, "blocked_extra", "blocked by policy", ""),
	}
	deferred := []tool.Tool{
		catalogTool(t, "shared_tool", "in both lists", ""),
		catalogTool(t, "catalog_only", "deferred only", ""),
	}
	policy := &ToolPolicy{Allow: []string{"plain_extra", "core_extra", "shared_tool", "catalog_only"}}
	cat, alwaysExtra := testCatalog(t, policy, extra, deferred, []string{"core_extra", "shared_tool", "ghost_tool"})

	extraNames := []string{}
	for _, tl := range alwaysExtra {
		extraNames = append(extraNames, tl.Name())
	}
	if !hasName(extraNames, "plain_extra") || !hasName(extraNames, "core_extra") {
		t.Fatalf("alwaysExtra = %v, want plain_extra + core_extra", extraNames)
	}
	if hasName(extraNames, "shared_tool") || hasName(extraNames, "blocked_extra") {
		t.Fatalf("alwaysExtra leaked shared/blocked: %v", extraNames)
	}

	s1 := rc("a1", "scope1", "thread1")
	initial := offeredNames(t, cat, s1)
	// shared_tool is core via the catalog: offered once, initially.
	count := 0
	for _, n := range initial {
		if n == "shared_tool" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("shared_tool offered %d times in %v", count, initial)
	}
	if hasName(initial, "catalog_only") {
		t.Fatalf("deferred tool offered initially: %v", initial)
	}
	// core_extra describe: already-loaded note (not in catalog).
	if d := cat.describe(cat.sessionKey(s1), "core_extra"); d["loaded"] != true || d["error"] != nil {
		t.Fatalf("describe core_extra = %v", d)
	}
}

// v0.2.4: concurrent sessions searching/loading stay isolated and
// race-free (run with -race in CI sense; here at least no panic /
// cross-talk under parallel load).
func TestDeferredConcurrentSessions(t *testing.T) {
	var deferred []tool.Tool
	for i := 0; i < 10; i++ {
		name := "tool_" + string(rune('a'+i))
		deferred = append(deferred, catalogTool(t, name, "capability "+name, "g"))
	}
	cat, _ := testCatalog(t, nil, nil, deferred, nil)

	done := make(chan string, 20)
	for i := 0; i < 20; i++ {
		go func(i int) {
			ctx := rc("a1", "scope", "thread-"+string(rune('a'+i%10)))
			key := cat.sessionKey(ctx)
			cat.search(key, "capability", 3)
			_ = offeredNames(t, cat, ctx)
			done <- key
		}(i)
	}
	for i := 0; i < 20; i++ {
		<-done
	}
	// A fresh session still starts from meta only.
	if names := offeredNames(t, cat, rc("a1", "scope", "fresh")); len(names) != 2 {
		t.Fatalf("fresh session offer = %v, want meta only", names)
	}
}

// v0.2.4: WithToolGroup preserves the execution surface exactly:
// a plain function tool stays Declaration+Run and does not claim
// the streaming surface (which the ADK flow dispatches first).
func TestWithToolGroupPreservesSurface(t *testing.T) {
	tl := catalogTool(t, "plain", "plain tool", "")
	wrapped := WithToolGroup(tl, "g1")
	if g, ok := wrapped.(ToolGrouper); !ok || g.ToolGroup() != "g1" {
		t.Fatalf("wrapped group = %v", wrapped)
	}
	if _, ok := wrapped.(interface {
		Run(ctx agent.Context, args any) (map[string]any, error)
	}); !ok {
		t.Fatal("wrapped lost Run")
	}
	if d, ok := wrapped.(interface {
		Declaration() *genai.FunctionDeclaration
	}); !ok || d.Declaration() == nil || d.Declaration().Name != "plain" {
		t.Fatal("wrapped lost Declaration")
	}
	if _, ok := wrapped.(interface {
		RunStream(ctx agent.Context, args any) iter.Seq2[string, error]
	}); ok {
		t.Fatal("wrapped falsely claims streaming surface")
	}
	if WithToolGroup(tl, "") != tl || WithToolGroup(nil, "g") != nil {
		t.Fatal("empty group / nil tool must pass through")
	}
}
