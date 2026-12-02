package agentkit

import (
	"sync"
	"time"

	"github.com/choirulanwar/agentkit/kittools"
)

// runKey composes the registry key from the session triple
// (Bab 5): agent name, scope hash (the ADK user ID), thread ID
// (the ADK session ID).
func runKey(agentName, scopeHash, threadID string) string {
	return agentName + "/" + scopeHash + "/" + threadID
}

// runState is the live bookkeeping of one run: its bash supervisor,
// token metering and tool-call record. It is created by Agent.Run
// (headless) or lazily by the turn callbacks (AG-UI handler path)
// and torn down when the turn ends.
type runState struct {
	key       string
	agentName string
	scopeHash string
	threadID  string
	workspace string
	startedAt time.Time
	// ephemeral is set for runStates created by the turn callbacks
	// (AG-UI handler path); they are torn down at turn end. Headless
	// runs manage their own lifecycle.
	ephemeral bool

	supervisor *kittools.Supervisor

	mu           sync.Mutex
	tokensByRole map[string]int64
	totalTokens  int64
	sessionBase  int64 // session usage recorded before this run
	toolsCalled  []string
	providerName string
	modelName    string
}

func (rs *runState) addUsage(role string, tokens int64) {
	if tokens <= 0 {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.tokensByRole[role] += tokens
	rs.totalTokens += tokens
}

func (rs *runState) addTool(name string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.toolsCalled = append(rs.toolsCalled, name)
}

func (rs *runState) totals() (map[string]int64, int64, []string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	byRole := make(map[string]int64, len(rs.tokensByRole))
	for k, v := range rs.tokensByRole {
		byRole[k] = v
	}
	return byRole, rs.totalTokens, append([]string(nil), rs.toolsCalled...)
}

// runRegistry tracks live runs by session key.
type runRegistry struct {
	mu sync.Mutex
	m  map[string]*runState
}

func newRunRegistry() *runRegistry { return &runRegistry{m: map[string]*runState{}} }

func (r *runRegistry) begin(agentName, scopeHash, threadID, workspace string) *runState {
	key := runKey(agentName, scopeHash, threadID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if rs, ok := r.m[key]; ok {
		return rs
	}
	rs := &runState{
		key: key, agentName: agentName, scopeHash: scopeHash, threadID: threadID,
		workspace: workspace, startedAt: time.Now(),
		supervisor:   kittools.NewSupervisor(),
		tokensByRole: map[string]int64{},
	}
	r.m[key] = rs
	return rs
}

func (r *runRegistry) get(agentName, scopeHash, threadID string) *runState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.m[runKey(agentName, scopeHash, threadID)]
}

func (r *runRegistry) end(agentName, scopeHash, threadID string) {
	key := runKey(agentName, scopeHash, threadID)
	r.mu.Lock()
	rs := r.m[key]
	delete(r.m, key)
	r.mu.Unlock()
	if rs != nil {
		rs.supervisor.KillAll()
	}
}

func (r *runRegistry) killAll() {
	r.mu.Lock()
	all := make([]*runState, 0, len(r.m))
	for _, rs := range r.m {
		all = append(all, rs)
	}
	r.m = map[string]*runState{}
	r.mu.Unlock()
	for _, rs := range all {
		rs.supervisor.KillAll()
	}
}
