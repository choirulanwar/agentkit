package agentkit

import (
	"context"
	"fmt"
	"net/http"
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

// aguiPrefix is the internal alis path prefix for one agent.
func aguiPrefix(agentName string) string { return "/agentkit-" + agentName }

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
// runtime consumes: it serves exactly one agent name.
type agentLoader struct {
	kit  *Kit
	name string
}

func (l *agentLoader) ListAgents() []string { return []string{l.name} }

func (l *agentLoader) LoadAgent(name string) (agent.Agent, error) {
	if name != "" && name != l.name {
		return nil, fmt.Errorf("agentkit: cannot load agent %q from loader for %q", name, l.name)
	}
	def, ok := l.kit.agents[l.name]
	if !ok {
		return nil, fmt.Errorf("agentkit: agent %q not found", l.name)
	}
	assembled, err := l.kit.assemble(context.Background(), def)
	if err != nil {
		return nil, err
	}
	return assembled.agent, nil
}

func (l *agentLoader) RootAgent() agent.Agent {
	a, err := l.LoadAgent(l.name)
	if err != nil {
		l.kit.logger.Error("agentkit: root agent build failed", "agent", l.name, "err", err)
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
		if _, ok := k.Agent(name); !ok {
			http.Error(w, "agentkit: unknown agent "+name, http.StatusNotFound)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = aguiPrefix(name) + "/run_sse"
		alismux.HTTPHandler().ServeHTTP(w, r2)
	})
}

// setupTransport registers one alis agui launcher per agent on the
// process-global alis mux (once per prefix per process: the first
// Kit to serve an agent name owns its routes; a later Kit can still
// register prefixes nobody claimed yet).
func (k *Kit) setupTransport() error {
	transportMu.Lock()
	defer transportMu.Unlock()
	for _, info := range k.Agents() {
		prefix := aguiPrefix(info.Name)
		if registeredPrefixes[prefix] {
			continue
		}
		sub := agui.NewLauncher(info.Name,
			agui.WithCORS(agui.CORSConfig{AllowedOrigins: []string{"*"}}),
			agui.WithInterceptor(scopeInterceptor{kit: k}),
			agui.WithMessagesSnapshotOnRunEnd(),
			// WithThreadService intentionally omitted (Bab 7 /
			// spaces-go lesson): its only constructor needs Cloud
			// Spanner. Threads are agentkit's own JSONL store.
		)
		if _, err := sub.Parse([]string{"--path_prefix=" + prefix}); err != nil {
			return fmt.Errorf("agentkit: parse agui flags for %q: %w", info.Name, err)
		}
		hr, ok := sub.(launchersweb.HostRouteSetup)
		if !ok {
			return fmt.Errorf("agentkit: agui launcher does not expose host routes")
		}
		cfg := &launcher.Config{
			AgentLoader:    &agentLoader{kit: k, name: info.Name},
			SessionService: k.store,
		}
		if err := hr.SetupHostRoutes(cfg); err != nil {
			return fmt.Errorf("agentkit: setup agui routes for %q: %w", info.Name, err)
		}
		registeredPrefixes[prefix] = true
	}
	return nil
}
