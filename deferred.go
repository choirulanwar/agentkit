package agentkit

import (
	"encoding/json"
	"fmt"
	"iter"
	"sort"
	"strings"
	"sync"
	"unicode"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"
)

// Deferred tool catalog (v0.2.4): progressive disclosure for large
// host tool catalogs. When Config.DeferredTools is non-empty, the
// catalog tools are NOT declared to the model up front. Instead the
// agent always gets two meta tools — search_tools and
// describe_tool — plus any Config.DeferredCore tools, and catalog
// tools become callable (as their native tool, never through a
// generic call wrapper) once search/describe loads them into the
// session. This keeps the initial tool list small no matter how
// large the host catalog grows, at the cost of one search step
// before first use of a capability.
//
// Semantics, precisely:
//
//   - ExtraTools keep their v0.2.3 always-loaded behavior, except
//     an ExtraTool whose name also appears in DeferredTools is
//     represented by the catalog entry (deferred, or always-loaded
//     when named in DeferredCore) and is not offered twice.
//   - DeferredCore names resolve against DeferredTools first, then
//     ExtraTools. Unresolved names (typo, or blocked by policy)
//     are logged and ignored.
//   - The agent's ToolPolicy applies to the catalog exactly as to
//     every other tool source: a tool outside a non-empty Allow
//     list is not searchable, not describable and never loaded or
//     offered, including when named in DeferredCore. Approval
//     requirements (ToolPolicy.RequireApproval and config.json
//     approval.requireForTools) still gate the actual call through
//     the existing confirmation wrapper; loading a tool via
//     search/describe never executes it and needs no approval.
//   - The meta tools themselves are always offered when the
//     catalog is enabled, even if an Allow list does not name
//     them: the catalog they can reach is already policy-filtered,
//     so they grant no capability the policy withheld. (An empty
//     non-nil Allow therefore still yields the two meta tools over
//     an empty catalog when DeferredTools is set.)
//   - Loaded tools are scoped per session (agent key + scope +
//     thread, from the ADK readonly context), isolated between
//     concurrent sessions, and persist across runs of the same
//     thread for the life of the process. The loaded set is
//     in-memory only: a process restart — or an assembly rebuild
//     after a definition/policy/root change — resets it, and the
//     agent simply searches again. At most
//     maxDeferredLoadedSessions sessions are retained per agent;
//     the least recently used loaded set is evicted beyond that.
//   - Built-in core tools, MCP tools and subagent tools are
//     unaffected: they stay always-loaded (policy-filtered) as in
//     v0.2.3, and subagents do not inherit the deferred catalog,
//     mirroring how they never inherited ExtraTools.
//   - With no DeferredTools, behavior is identical to v0.2.3:
//     no meta tools, ExtraTools always loaded.

// SearchToolsName and DescribeToolName are the meta tool names the
// deferred catalog adds. Hosts may reference them in policies or
// instructions; catalog tools using these names are dropped (the
// meta tools win).
const (
	SearchToolsName  = "search_tools"
	DescribeToolName = "describe_tool"
)

// DeferredToolsGuidance is instruction text hosts can append to an
// agent's instruction (e.g. via Config.ExtraInstruction) when the
// deferred catalog is enabled. The meta tool descriptions carry
// the same guidance, so appending this is recommended but not
// required; agentkit does not inject it automatically, keeping
// instruction composition under host control.
const DeferredToolsGuidance = "Most of your tools are not loaded up front. " +
	"When you need a capability you do not already have loaded, call search_tools with keywords describing it BEFORE acting or saying it is unavailable; matching tools load for this session and are then callable directly by name. " +
	"Use describe_tool to see a tool's full input schema before first use when you are unsure of its arguments. " +
	"An empty search_tools query shows a catalog overview without loading anything."

// ToolGrouper is the optional interface a catalog tool can
// implement to label its group (e.g. "products", "media") in
// search results and the empty-query overview. Tools without it
// report an empty group.
//
// Hosts whose tool type does not implement ToolGrouper should
// attach the label with WithToolGroup rather than wrapping the
// tool in a struct embedding tool.Tool: such a wrapper hides the
// Declaration/Run methods the ADK flow needs, making the tool
// undeclarable and uncallable.
type ToolGrouper interface {
	ToolGroup() string
}

// WithToolGroup returns t labeled with group for the deferred
// catalog, preserving exactly the execution surface t exposes
// (Declaration/Run, Declaration/RunStream, ProcessRequest) so
// the ADK flow dispatches it as it would the bare tool.
func WithToolGroup(t tool.Tool, group string) tool.Tool {
	if t == nil || group == "" {
		return t
	}
	base := groupBase{t: t, group: group}
	_, runnable := t.(interface {
		Declaration() *genai.FunctionDeclaration
		Run(ctx agent.Context, args any) (map[string]any, error)
	})
	_, streaming := t.(interface {
		Declaration() *genai.FunctionDeclaration
		RunStream(ctx agent.Context, args any) iter.Seq2[string, error]
	})
	_, processor := t.(interface {
		ProcessRequest(ctx agent.Context, req *model.LLMRequest) error
	})
	switch {
	case runnable && streaming && processor:
		return groupRunStreamProcessor{groupRunStream{groupDecl{base}}}
	case runnable && streaming:
		return groupRunStream{groupDecl{base}}
	case runnable && processor:
		return groupRunProcessor{groupRun{groupDecl{base}}}
	case runnable:
		return groupRun{groupDecl{base}}
	case streaming && processor:
		return groupStreamProcessor{groupStream{groupDecl{base}}}
	case streaming:
		return groupStream{groupDecl{base}}
	case processor:
		return groupProcessor{base}
	default:
		return base
	}
}

type groupBase struct {
	t     tool.Tool
	group string
}

func (g groupBase) Name() string        { return g.t.Name() }
func (g groupBase) Description() string { return g.t.Description() }
func (g groupBase) IsLongRunning() bool { return g.t.IsLongRunning() }
func (g groupBase) ToolGroup() string   { return g.group }
func (g groupBase) Unwrap() tool.Tool   { return g.t }
func (g groupBase) processRequest(ctx agent.Context, req *model.LLMRequest) error {
	return g.t.(interface {
		ProcessRequest(ctx agent.Context, req *model.LLMRequest) error
	}).ProcessRequest(ctx, req)
}

type groupDecl struct{ groupBase }

func (g groupDecl) Declaration() *genai.FunctionDeclaration {
	return g.t.(interface {
		Declaration() *genai.FunctionDeclaration
	}).Declaration()
}

type groupRun struct{ groupDecl }

func (g groupRun) Run(ctx agent.Context, args any) (map[string]any, error) {
	return g.t.(interface {
		Run(ctx agent.Context, args any) (map[string]any, error)
	}).Run(ctx, args)
}

type groupStream struct{ groupDecl }

func (g groupStream) RunStream(ctx agent.Context, args any) iter.Seq2[string, error] {
	return g.t.(interface {
		RunStream(ctx agent.Context, args any) iter.Seq2[string, error]
	}).RunStream(ctx, args)
}

type groupRunStream struct{ groupDecl }

func (g groupRunStream) Run(ctx agent.Context, args any) (map[string]any, error) {
	return g.t.(interface {
		Run(ctx agent.Context, args any) (map[string]any, error)
	}).Run(ctx, args)
}

func (g groupRunStream) RunStream(ctx agent.Context, args any) iter.Seq2[string, error] {
	return g.t.(interface {
		RunStream(ctx agent.Context, args any) iter.Seq2[string, error]
	}).RunStream(ctx, args)
}

type groupProcessor struct{ groupBase }

func (g groupProcessor) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return g.processRequest(ctx, req)
}

type groupRunProcessor struct{ groupRun }

func (g groupRunProcessor) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return g.processRequest(ctx, req)
}

type groupStreamProcessor struct{ groupStream }

func (g groupStreamProcessor) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return g.processRequest(ctx, req)
}

type groupRunStreamProcessor struct{ groupRunStream }

func (g groupRunStreamProcessor) ProcessRequest(ctx agent.Context, req *model.LLMRequest) error {
	return g.processRequest(ctx, req)
}

const (
	defaultSearchLimit = 8
	maxSearchLimit     = 20
	// maxDeferredLoadedSessions bounds retained per-session loaded
	// sets per assembled agent (least recently used evicted).
	maxDeferredLoadedSessions = 2048
)

// deferredEntry is one policy-allowed catalog tool plus its
// precomputed search index.
type deferredEntry struct {
	tool       tool.Tool
	group      string
	nameLower  string
	descLower  string
	groupLower string
	nameTokens map[string]bool
	descTokens map[string]bool
}

// deferredCatalog is the per-assembled-agent catalog: the allowed
// entries, the always-loaded core subset, the meta tools, and the
// per-session loaded sets. Safe for concurrent use.
type deferredCatalog struct {
	agentKey    string
	entries     map[string]*deferredEntry
	names       []string // entry names, sorted ascending
	core        map[string]bool
	coreNames   []string // core entry names, sorted ascending
	knownLoaded map[string]bool
	meta        []tool.Tool

	mu      sync.Mutex
	loaded  map[string]map[string]bool
	lastUse map[string]uint64
	seq     uint64
}

// buildDeferredCatalog partitions the host tools into the deferred
// catalog and the always-loaded ExtraTools remainder, applying the
// agent's ToolPolicy. builtinNames are the always-loaded built-in
// tool names (for describe hints and core-name resolution).
func (k *Kit) buildDeferredCatalog(def *AgentDef, builtinNames []string) (cat *deferredCatalog, alwaysExtra []tool.Tool, err error) {
	policy := def.ToolPolicy
	coreSet := map[string]bool{}
	for _, n := range k.cfg.DeferredCore {
		if n != "" {
			coreSet[n] = true
		}
	}

	cat = &deferredCatalog{
		agentKey:    def.Key(),
		entries:     map[string]*deferredEntry{},
		core:        map[string]bool{},
		knownLoaded: map[string]bool{},
		loaded:      map[string]map[string]bool{},
		lastUse:     map[string]uint64{},
	}
	for _, n := range builtinNames {
		cat.knownLoaded[n] = true
	}

	for _, t := range k.cfg.DeferredTools {
		if t == nil {
			continue
		}
		name := t.Name()
		if name == SearchToolsName || name == DescribeToolName {
			k.logger.Warn("agentkit: deferred catalog tool dropped, name reserved for meta tool", "tool", name)
			continue
		}
		if _, dup := cat.entries[name]; dup {
			k.logger.Warn("agentkit: duplicate deferred catalog tool dropped, first wins", "tool", name)
			continue
		}
		if !policy.Allows(name) {
			continue // blocked: not searchable, describable or loadable
		}
		group := ""
		if g, ok := t.(ToolGrouper); ok {
			group = g.ToolGroup()
		}
		cat.entries[name] = &deferredEntry{
			tool:       t,
			group:      group,
			nameLower:  strings.ToLower(name),
			descLower:  strings.ToLower(t.Description()),
			groupLower: strings.ToLower(group),
			nameTokens: tokenSet(name),
			descTokens: tokenSet(t.Description()),
		}
		if coreSet[name] {
			cat.core[name] = true
		}
	}
	for name := range cat.entries {
		cat.names = append(cat.names, name)
	}
	sort.Strings(cat.names)
	for name := range cat.core {
		cat.coreNames = append(cat.coreNames, name)
	}
	sort.Strings(cat.coreNames)

	seenExtra := map[string]bool{}
	for _, t := range k.cfg.ExtraTools {
		if t == nil {
			continue
		}
		name := t.Name()
		if name == SearchToolsName || name == DescribeToolName {
			k.logger.Warn("agentkit: extra tool dropped, name reserved for deferred meta tool", "tool", name)
			continue
		}
		if _, inCatalog := cat.entries[name]; inCatalog {
			continue // represented by the catalog entry, never offered twice
		}
		if seenExtra[name] {
			continue
		}
		seenExtra[name] = true
		if !policy.Allows(name) {
			continue
		}
		// Plain ExtraTools and DeferredCore names that only exist
		// as ExtraTools both stay always-loaded (back-compat).
		alwaysExtra = append(alwaysExtra, t)
		cat.knownLoaded[name] = true
	}

	for name := range coreSet {
		if cat.core[name] || cat.knownLoaded[name] {
			continue
		}
		k.logger.Warn("agentkit: DeferredCore name not loaded (unknown tool or blocked by policy)", "tool", name, "agent", def.Key())
	}

	meta, err := cat.metaTools()
	if err != nil {
		return nil, nil, err
	}
	cat.meta = meta
	return cat, alwaysExtra, nil
}

// alwaysLoadedNames lists the names offered before any search:
// the meta tools plus the core catalog tools.
func (c *deferredCatalog) alwaysLoadedNames() []string {
	out := []string{SearchToolsName, DescribeToolName}
	return append(out, c.coreNames...)
}

// sessionKey scopes a loaded set to one session: agent key plus
// the ADK session triple (app/agent, scope/user, thread). A nil
// context keys to the agent alone, which only ever holds the
// meta+core offer in practice (no handler runs without a session).
func (c *deferredCatalog) sessionKey(ctx agent.ReadonlyContext) string {
	if ctx == nil {
		return c.agentKey
	}
	return c.agentKey + "\x00" + ctx.AppName() + "\x00" + ctx.UserID() + "\x00" + ctx.SessionID()
}

// load marks names loaded for the session, evicting the least
// recently used session beyond the retention cap.
func (c *deferredCatalog) load(key string, names []string) {
	if len(names) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	set, ok := c.loaded[key]
	if !ok {
		set = map[string]bool{}
		c.loaded[key] = set
	}
	for _, n := range names {
		set[n] = true
	}
	c.seq++
	c.lastUse[key] = c.seq
	for len(c.loaded) > maxDeferredLoadedSessions {
		var lruKey string
		var lruSeq uint64
		first := true
		for k2, s := range c.lastUse {
			if k2 == key {
				continue
			}
			if first || s < lruSeq {
				lruKey, lruSeq, first = k2, s, false
			}
		}
		if first {
			break
		}
		delete(c.loaded, lruKey)
		delete(c.lastUse, lruKey)
	}
}

// loadedNames returns the session's loaded tool names, sorted.
func (c *deferredCatalog) loadedNames(key string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	set := c.loaded[key]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	c.seq++
	c.lastUse[key] = c.seq
	return out
}

// deferredToolset offers meta + core + the session's loaded tools.
// ADK resolves toolsets per model step, so tools loaded by a
// search/describe call appear on the very next step.
type deferredToolset struct{ cat *deferredCatalog }

func (s deferredToolset) Name() string { return "agentkit-deferred" }

func (s deferredToolset) Tools(ctx agent.ReadonlyContext) ([]tool.Tool, error) {
	c := s.cat
	out := make([]tool.Tool, 0, len(c.meta)+len(c.coreNames)+4)
	out = append(out, c.meta...)
	offered := map[string]bool{SearchToolsName: true, DescribeToolName: true}
	for _, name := range c.coreNames {
		out = append(out, c.entries[name].tool)
		offered[name] = true
	}
	for _, name := range c.loadedNames(c.sessionKey(ctx)) {
		if offered[name] {
			continue
		}
		if e, ok := c.entries[name]; ok {
			out = append(out, e.tool)
			offered[name] = true
		}
	}
	return out, nil
}

type searchToolsArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
}

type describeToolArgs struct {
	Name string `json:"name"`
}

func (c *deferredCatalog) metaTools() ([]tool.Tool, error) {
	search, err := functiontool.New(functiontool.Config{
		Name: SearchToolsName,
		Description: "Search the deferred tool catalog for capabilities that are not loaded yet. " +
			"Call this BEFORE acting whenever you need a capability you do not already have loaded, and never claim a capability is unavailable without searching first. " +
			"Matching tools are loaded for this session and become callable directly by name on your next step. " +
			"Args: query (keywords), optional limit (default 8, max 20). " +
			"An empty query returns a catalog overview (group counts and a preview) without loading anything.",
	}, func(ctx agent.Context, args searchToolsArgs) (map[string]any, error) {
		return c.search(c.sessionKey(ctx), args.Query, args.Limit), nil
	})
	if err != nil {
		return nil, err
	}
	describe, err := functiontool.New(functiontool.Config{
		Name: DescribeToolName,
		Description: "Get the full description and input schema of one deferred catalog tool by exact name, and load it for this session so it is callable directly by name on your next step. " +
			"Use before first use when you are unsure of a tool's arguments. If you do not know the exact name, use search_tools first.",
	}, func(ctx agent.Context, args describeToolArgs) (map[string]any, error) {
		return c.describe(c.sessionKey(ctx), args.Name), nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{search, describe}, nil
}

func clampSearchLimit(limit int) int {
	if limit <= 0 {
		return defaultSearchLimit
	}
	if limit > maxSearchLimit {
		return maxSearchLimit
	}
	return limit
}

// search implements search_tools. A non-empty query scores every
// non-core catalog entry, loads the top matches for the session
// and returns them. An empty query returns an overview and loads
// nothing.
func (c *deferredCatalog) search(key, query string, limit int) map[string]any {
	limit = clampSearchLimit(limit)
	query = strings.TrimSpace(query)
	if query == "" {
		return c.overview(limit)
	}

	type scored struct {
		name  string
		score int
	}
	tokens := tokenize(query)
	phrase := strings.ToLower(query)
	var matches []scored
	for _, name := range c.names {
		if c.core[name] {
			continue // already loaded; search is for what is missing
		}
		if s := scoreEntry(c.entries[name], tokens, phrase); s > 0 {
			matches = append(matches, scored{name, s})
		}
	}
	// Deterministic: score descending, name ascending.
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].name < matches[j].name
	})

	total := len(matches)
	if len(matches) > limit {
		matches = matches[:limit]
	}
	tools := make([]map[string]any, 0, len(matches))
	loaded := make([]string, 0, len(matches))
	for _, m := range matches {
		e := c.entries[m.name]
		tools = append(tools, map[string]any{
			"name":        m.name,
			"description": e.tool.Description(),
			"group":       e.group,
		})
		loaded = append(loaded, m.name)
	}
	c.load(key, loaded)

	note := "These tools are now loaded for this session; call them directly by name. Use describe_tool for a tool's full input schema if unsure of its arguments."
	if total == 0 {
		note = "No catalog tool matched. Try broader or different keywords, or call search_tools with an empty query for a catalog overview."
	} else if total > len(loaded) {
		note = fmt.Sprintf("Showing the top %d of %d matches; they are now loaded for this session and callable directly by name. Narrow the query to surface others.", len(loaded), total)
	}
	return map[string]any{
		"query":         query,
		"total_matches": total,
		"tools":         tools,
		"loaded":        loaded,
		"note":          note,
	}
}

// overview implements the empty-query search: group counts over
// the whole allowed catalog, the always-loaded core names, and a
// name-ordered preview of deferred tools. Nothing is loaded.
func (c *deferredCatalog) overview(limit int) map[string]any {
	counts := map[string]int{}
	for _, name := range c.names {
		g := c.entries[name].group
		if g == "" {
			g = "general"
		}
		counts[g]++
	}
	groupNames := make([]string, 0, len(counts))
	for g := range counts {
		groupNames = append(groupNames, g)
	}
	sort.Strings(groupNames)
	groups := make([]map[string]any, 0, len(groupNames))
	for _, g := range groupNames {
		groups = append(groups, map[string]any{"group": g, "count": counts[g]})
	}

	preview := make([]map[string]any, 0, limit)
	for _, name := range c.names {
		if c.core[name] {
			continue
		}
		if len(preview) >= limit {
			break
		}
		e := c.entries[name]
		preview = append(preview, map[string]any{
			"name":        name,
			"description": e.tool.Description(),
			"group":       e.group,
		})
	}
	coreNames := c.coreNames
	if coreNames == nil {
		coreNames = []string{}
	}
	return map[string]any{
		"query":       "",
		"total_tools": len(c.names),
		"groups":      groups,
		"core_tools":  coreNames,
		"tools":       preview,
		"loaded":      []string{},
		"note":        "Catalog overview only; nothing was loaded. Search with keywords describing the capability you need, or describe_tool by exact name, to load tools. Core tools are already loaded. Ungrouped tools count under \"general\".",
	}
}

// describe implements describe_tool: full detail plus load for a
// catalog tool, a clear error result (never a panic, never a Go
// error the model cannot act on) for unknown or policy-blocked
// names.
func (c *deferredCatalog) describe(key, name string) map[string]any {
	name = strings.TrimSpace(name)
	if name == "" {
		return map[string]any{"error": "describe_tool requires a tool name; use search_tools to find available tools."}
	}
	e, ok := c.entries[name]
	if !ok {
		if c.knownLoaded[name] {
			return map[string]any{
				"name":   name,
				"loaded": true,
				"note":   "This tool is already loaded and callable directly by name; it is not part of the deferred catalog.",
			}
		}
		return map[string]any{
			"error": fmt.Sprintf("tool %q is not available in the deferred catalog (unknown name or blocked by policy). Use search_tools to find available tools.", name),
		}
	}
	c.load(key, []string{name})
	out := map[string]any{
		"name":        name,
		"description": e.tool.Description(),
		"group":       e.group,
		"loaded":      true,
		"note":        "This tool is now loaded for this session; call it directly by name.",
	}
	if schema := toolInputSchema(e.tool); schema != nil {
		out["input_schema"] = schema
	} else {
		out["input_schema"] = nil
		out["note"] = "This tool is now loaded for this session; call it directly by name. Its input schema is not exposed; follow the description for arguments."
	}
	return out
}

// toolInputSchema extracts a tool's input schema from its ADK
// function declaration when it exposes one, normalized to plain
// JSON values. Nil when the tool exposes no declaration/schema.
func toolInputSchema(t tool.Tool) any {
	// Unwrap host wrappers (including WithToolGroup) that expose
	// their inner tool but not its Declaration.
	for {
		if _, ok := t.(interface {
			Declaration() *genai.FunctionDeclaration
		}); ok {
			break
		}
		u, ok := t.(interface{ Unwrap() tool.Tool })
		if !ok || u.Unwrap() == nil || u.Unwrap() == t {
			break
		}
		t = u.Unwrap()
	}
	d, ok := t.(interface {
		Declaration() *genai.FunctionDeclaration
	})
	if !ok {
		return nil
	}
	decl := d.Declaration()
	if decl == nil {
		return nil
	}
	var raw any
	switch {
	case decl.ParametersJsonSchema != nil:
		raw = decl.ParametersJsonSchema
	case decl.Parameters != nil:
		raw = decl.Parameters
	default:
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

// scoreEntry ranks one entry against the query tokens. Name hits
// outweigh description hits; exact token hits outweigh substring
// hits; a full-phrase hit is a strong signal.
func scoreEntry(e *deferredEntry, tokens []string, phrase string) int {
	score := 0
	for _, qt := range tokens {
		switch {
		case e.nameTokens[qt]:
			score += 10
		case strings.Contains(e.nameLower, qt):
			score += 6
		}
		switch {
		case e.descTokens[qt]:
			score += 3
		case strings.Contains(e.descLower, qt):
			score += 1
		}
		switch {
		case e.groupLower == qt:
			score += 4
		case e.groupLower != "" && strings.Contains(e.groupLower, qt):
			score += 2
		}
	}
	if phrase != "" {
		if strings.Contains(e.nameLower, phrase) {
			score += 15
		}
		if strings.Contains(e.descLower, phrase) {
			score += 5
		}
	}
	return score
}

// tokenize splits text into lowercase word tokens on
// non-alphanumeric boundaries and camelCase transitions, so
// "schedule_task", "scheduleTask" and "schedule task" all yield
// [schedule task].
func tokenize(s string) []string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsDigit(prev)) {
			b.WriteByte(' ')
		}
		b.WriteRune(unicode.ToLower(r))
		prev = r
	}
	return strings.FieldsFunc(b.String(), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func tokenSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, t := range tokenize(s) {
		out[t] = true
	}
	return out
}
