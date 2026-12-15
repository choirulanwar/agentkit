package agentkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/cmd/launcher"

	agui "go.alis.build/adk/launchers/agui"
	launchersweb "go.alis.build/adk/launchers/web"
	alismux "go.alis.build/mux"
)

// Bab 7 transport: the AG-UI endpoint, implemented with the alis
// agui sublauncher behind agentkit's own handler (Bab 7.4 — alis
// never appears in agentkit's public API).
//
// alis registers its routes on a process-global mux, so routes for
// a given agent prefix can be registered exactly once per process:
// the first Kit to serve an agent name owns its routes. agentkit's
// handler selects the agent per request (X-Agentkit-Agent header,
// Bab 7.1) and forwards to the matching per-agent prefix on the
// alis mux. The host forwards the caller's scope via the
// X-Agentkit-Scope header; agentkit hashes it into the ADK user ID,
// which makes the session key exactly the Bab 5 triple
// (agent, scopeHash, threadID).

var (
	transportMu        sync.Mutex
	registeredPrefixes = map[string]bool{}
)

// scopeHeader is the header a host uses to forward the caller's
// scope to the AG-UI endpoint.
const scopeHeader = "X-Agentkit-Scope"

// agentHeader selects the agent for a request (Bab 7.1).
const agentHeader = "X-Agentkit-Agent"

// modelHeader carries an optional per-run model override (Bab 7.5):
// the host's proxy sets it to a model name and the run's main agent
// resolves that model on the agent's configured provider instead of
// the role's configured model. Absent or empty = config behavior.
const modelHeader = "X-Agentkit-Model"

// reasoningHeader carries an optional per-run reasoning level
// (Bab 7.5): one of ReasoningLevels. The main agent's model call
// turns it into the provider's reasoning_effort parameter. Absent
// or empty = no reasoning parameter is sent (provider default).
const reasoningHeader = "X-Agentkit-Reasoning"

// aguiPrefix is the internal alis path prefix for one file-based
// agent (v0.1 scheme, unchanged).
func aguiPrefix(agentName string) string { return "/agentkit-" + agentName }

// aguiPrefixFor is the internal alis path prefix for a resolved
// definition. Host-supplied IDs may contain characters that are
// unsafe in a path, so they are sanitized and suffixed with a short
// hash of the exact key to stay unique.
func aguiPrefixFor(def *AgentDef) string {
	if def.ID == "" {
		return aguiPrefix(def.Name)
	}
	var b strings.Builder
	for _, r := range def.ID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	sum := sha256.Sum256([]byte(def.Key()))
	return "/agentkit-" + b.String() + "-" + hex.EncodeToString(sum[:4])
}

// scopeInterceptor supplies the AG-UI user identity from the
// host-forwarded scope header: userID = scopeHash(scope).
type scopeInterceptor struct{ kit *Kit }

func (s scopeInterceptor) Before(ctx context.Context, callCtx *agui.CallContext, req *types.RunAgentInput, httpRequest *http.Request) (context.Context, error) {
	scope := httpRequest.Header.Get(scopeHeader)
	if scope == "" {
		scope = "default"
	}
	if callCtx.User == nil {
		callCtx.User = &agui.User{}
	}
	callCtx.User.Name = ScopeHash(scope)
	callCtx.User.Authenticated = true
	// Per-run model + reasoning overrides (Bab 7.5): they ride the
	// run's context down to the main agent's model call; neither is
	// persisted, so neither can leak into a later run.
	if model := httpRequest.Header.Get(modelHeader); model != "" {
		ctx = withModelOverride(ctx, model)
	}
	if level := httpRequest.Header.Get(reasoningHeader); level != "" {
		ctx = withReasoningOverride(ctx, level)
	}
	return ctx, nil
}

func (s scopeInterceptor) OnEmit(ctx context.Context, callCtx *agui.CallContext, event events.Event) (events.Event, error) {
	// Feed the host's OnEvent with the AG-UI stream of handler runs.
	if s.kit.cfg.OnEvent != nil {
		s.kit.emit(Event{Type: EventType(event.Type()), Timestamp: time.Now()})
	}
	return event, nil
}

func (s scopeInterceptor) After(ctx context.Context, callCtx *agui.CallContext, err error) error {
	return nil
}

// agentLoader adapts a Kit to the ADK agent.Loader the alis
// runtime consumes: it serves exactly one agent key. For a
// host-supplied agent (id set, v0.2) the definition is re-resolved
// from the AgentSource on every load, so host edits apply to the
// next run; scope is the owner scope the route was registered
// under, and Handler re-validates ownership per request before
// forwarding.
type agentLoader struct {
	kit   *Kit
	key   string // session app name: def.Key()
	scope string // owner scope for source agents
	id    string // AgentSource id; empty = file-based agent named key
	// runtime is the ADK agent name (agentRuntimeName); the alis
	// runtime may ask the loader for the agent by that name.
	runtime string
}

func (l *agentLoader) ListAgents() []string { return []string{l.key} }

func (l *agentLoader) LoadAgent(name string) (agent.Agent, error) {
	if name != "" && name != l.key && name != l.runtime {
		return nil, fmt.Errorf("agentkit: cannot load agent %q from loader for %q", name, l.key)
	}
	var def *AgentDef
	if l.id != "" {
		a, err := l.kit.AgentFor(context.Background(), l.scope, l.id)
		if err != nil {
			return nil, err
		}
		def = a.def
	} else {
		l.kit.mu.Lock()
		d, ok := l.kit.agents[l.key]
		l.kit.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("agentkit: agent %q not found", l.key)
		}
		def = d
	}
	assembled, err := l.kit.assemble(context.Background(), def)
	if err != nil {
		return nil, err
	}
	return assembled.agent, nil
}

func (l *agentLoader) RootAgent() agent.Agent {
	a, err := l.LoadAgent(l.key)
	if err != nil {
		l.kit.logger.Error("agentkit: root agent build failed", "agent", l.key, "err", err)
		return nil
	}
	return a
}

// Handler returns the mountable AG-UI http.Handler (Bab 4, Bab 7).
// It serves POST <mount>/run_sse for every agent of the kit. The
// handler performs no auth: host middleware wraps it (Bab 4).
func (k *Kit) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := k.setupTransport(); err != nil {
			http.Error(w, "agentkit transport setup failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		scope := r.Header.Get(scopeHeader)
		if scope == "" {
			scope = "default"
		}
		name := r.Header.Get(agentHeader)
		if name == "" {
			infos := k.Agents()
			if len(infos) == 0 {
				http.Error(w, "agentkit: no agents configured", http.StatusNotFound)
				return
			}
			name = infos[0].Name
			k.logger.Debug("agentkit: no agent header, defaulting", "agent", name)
		}
		// Resolve per scope (v0.2): host-supplied agents are only
		// visible to their owner scope; file agents resolve for
		// every scope as in v0.1.
		resolved, err := k.AgentFor(r.Context(), scope, name)
		if err != nil {
			if errors.Is(err, ErrAgentNotFound) {
				http.Error(w, "agentkit: unknown agent "+name, http.StatusNotFound)
			} else {
				http.Error(w, "agentkit: agent lookup failed: "+err.Error(), http.StatusInternalServerError)
			}
			return
		}
		prefix, err := k.ensureTransportFor(resolved.def, scope)
		if err != nil {
			http.Error(w, "agentkit transport setup failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = prefix + "/run_sse"
		alismux.HTTPHandler().ServeHTTP(w, r2)
	})
}

// setupTransport registers one alis agui launcher per agent on the
// process-global alis mux (once per prefix per process: the first
// Kit to serve an agent name owns its routes; a later Kit can still
// register prefixes nobody claimed yet).
func (k *Kit) setupTransport() error {
	for _, info := range k.Agents() {
		if _, err := k.registerAgentRoute(&AgentDef{Name: info.Name}, ""); err != nil {
			return err
		}
	}
	return nil
}

// ensureTransportFor registers the AG-UI route for one resolved
// definition on first use (host-supplied agents are not known at
// setup time) and returns its internal prefix.
func (k *Kit) ensureTransportFor(def *AgentDef, scope string) (string, error) {
	return k.registerAgentRoute(def, scope)
}

// registerAgentRoute registers one alis agui launcher for def on
// the process-global alis mux, once per prefix per process. The
// launcher app name is def.Key(), so handler sessions share the
// Bab 5 triple with headless runs.
func (k *Kit) registerAgentRoute(def *AgentDef, scope string) (string, error) {
	prefix := aguiPrefixFor(def)
	transportMu.Lock()
	defer transportMu.Unlock()
	if registeredPrefixes[prefix] {
		return prefix, nil
	}
	loader := &agentLoader{kit: k, key: def.Key(), scope: scope, runtime: agentRuntimeName(def)}
	if def.ID != "" {
		loader.id = def.ID
	}
	sub := agui.NewLauncher(def.Key(),
		agui.WithCORS(agui.CORSConfig{AllowedOrigins: []string{"*"}}),
		agui.WithInterceptor(scopeInterceptor{kit: k}),
		agui.WithMessagesSnapshotOnRunEnd(),
		// WithThreadService intentionally omitted (Bab 7 /
		// spaces-go lesson): its only constructor needs Cloud
		// Spanner. Threads are agentkit's own JSONL store.
	)
	if _, err := sub.Parse([]string{"--path_prefix=" + prefix}); err != nil {
		return "", fmt.Errorf("agentkit: parse agui flags for %q: %w", def.Key(), err)
	}
	hr, ok := sub.(launchersweb.HostRouteSetup)
	if !ok {
		return "", fmt.Errorf("agentkit: agui launcher does not expose host routes")
	}
	cfg := &launcher.Config{
		AgentLoader:    loader,
		SessionService: k.store,
	}
	if err := hr.SetupHostRoutes(cfg); err != nil {
		return "", fmt.Errorf("agentkit: setup agui routes for %q: %w", def.Key(), err)
	}
	registeredPrefixes[prefix] = true
	return prefix, nil
}
