package agentkit

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/adk/v2/session"
)

// SessionStore is the pluggable session storage of Bab 5. It is the
// ADK session.Service interface; hosts may substitute their own
// implementation (including one backed by the host's database)
// through Config.SessionStore. The default is JSONL files.
type SessionStore interface {
	session.Service
}

// SessionHistoryStore is an optional SessionStore extension:
// direct access to a session's stored events.
type SessionHistoryStore interface {
	History(ctx context.Context, agentName, scopeHash, threadID string) ([]*session.Event, error)
}

// SessionUsageStore is an optional SessionStore extension: the
// cumulative token usage recorded for a session (budget Bab 8.7).
type SessionUsageStore interface {
	SessionUsage(ctx context.Context, agentName, scopeHash, threadID string) (int64, error)
	RecordSessionUsage(ctx context.Context, agentName, scopeHash, threadID string, totalTokens int64) error
}

// SessionReplacer is an optional SessionStore extension used by
// autocompact (Bab 5): atomically replace a session's events.
type SessionReplacer interface {
	ReplaceEvents(ctx context.Context, agentName, scopeHash, threadID string, events []*session.Event) error
}

// ---------------------------------------------------------------------------
// JSONL implementation
// ---------------------------------------------------------------------------

type jsonlMeta struct {
	Agent     string    `json:"agent"`
	ScopeHash string    `json:"scopeHash"`
	ThreadID  string    `json:"threadId"`
	CreatedAt time.Time `json:"createdAt"`
	Version   string    `json:"agentkitVersion"`
}

// JSONLSessionStore is the default SessionStore: one append-only
// JSONL file per (agent, scopeHash, thread) under
// <root>/sessions/<agent>/<scopeHash>/<threadID>.jsonl (Bab 5).
type JSONLSessionStore struct {
	root   string
	logger *slog.Logger
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
}

// NewJSONLSessionStore creates the store rooted at an agentkit root.
func NewJSONLSessionStore(root string, logger *slog.Logger) *JSONLSessionStore {
	if logger == nil {
		logger = slog.Default()
	}
	return &JSONLSessionStore{root: root, logger: logger, locks: map[string]*sync.Mutex{}}
}

func validThreadID(id string) bool {
	return id != "" && !strings.ContainsAny(id, "/\\") && id != "." && id != ".."
}

func (s *JSONLSessionStore) filePath(agentName, scopeHash, threadID string) (string, error) {
	if !validThreadID(threadID) {
		return "", fmt.Errorf("agentkit: invalid thread ID %q", threadID)
	}
	if !validThreadID(agentName) || !validThreadID(scopeHash) {
		return "", fmt.Errorf("agentkit: invalid session key component")
	}
	return filepath.Join(s.root, "sessions", agentName, scopeHash, threadID+".jsonl"), nil
}

func (s *JSONLSessionStore) usagePath(agentName, scopeHash, threadID string) (string, error) {
	p, err := s.filePath(agentName, scopeHash, threadID)
	if err != nil {
		return "", err
	}
	return p + ".usage.json", nil
}

func (s *JSONLSessionStore) appStatePath(agentName string) string {
	return filepath.Join(s.root, "sessions", agentName, "_appstate.json")
}

func (s *JSONLSessionStore) userStatePath(agentName, scopeHash string) string {
	return filepath.Join(s.root, "sessions", agentName, scopeHash, "_userstate.json")
}

func (s *JSONLSessionStore) lockFor(path string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[path]
	if !ok {
		l = &sync.Mutex{}
		s.locks[path] = l
	}
	return l
}

// --- file loading ---

type loadedSession struct {
	meta   jsonlMeta
	events []*session.Event
	state  map[string]any // session-level state, folded from deltas
}

func (s *JSONLSessionStore) load(agentName, scopeHash, threadID string) (*loadedSession, error) {
	path, err := s.filePath(agentName, scopeHash, threadID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %q", session.ErrNotFound, threadID)
	}
	if err != nil {
		return nil, err
	}
	ls := &loadedSession{state: map[string]any{}}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var probe struct {
			Meta  *jsonlMeta     `json:"_meta"`
			State map[string]any `json:"_state"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err == nil && probe.Meta != nil {
			ls.meta = *probe.Meta
			continue
		}
		if err := json.Unmarshal([]byte(line), &probe); err == nil && probe.State != nil {
			for k, v := range probe.State {
				ls.state[k] = v
			}
			continue
		}
		var ev session.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			s.logger.Warn("agentkit: skipping corrupt session line", "path", path, "err", err)
			continue
		}
		evCopy := ev
		ls.events = append(ls.events, &evCopy)
		_, _, sessionDelta := extractStateDeltas(ev.Actions.StateDelta)
		for k, v := range sessionDelta {
			ls.state[k] = v
		}
	}
	return ls, nil
}

func (s *JSONLSessionStore) readStateFile(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	m := map[string]any{}
	if err := json.Unmarshal(data, &m); err != nil {
		return map[string]any{}
	}
	return m
}

func (s *JSONLSessionStore) writeStateFile(path string, m map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *JSONLSessionStore) mergedState(agentName, scopeHash string, sessionState map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range s.readStateFile(s.appStatePath(agentName)) {
		out[k] = v
	}
	for k, v := range s.readStateFile(s.userStatePath(agentName, scopeHash)) {
		out[k] = v
	}
	for k, v := range sessionState {
		out[k] = v
	}
	return out
}

// extractStateDeltas splits a state delta by ADK key prefix.
func extractStateDeltas(delta map[string]any) (app, user, sess map[string]any) {
	app, user, sess = map[string]any{}, map[string]any{}, map[string]any{}
	for k, v := range delta {
		switch {
		case strings.HasPrefix(k, session.KeyPrefixApp):
			app[k] = v
		case strings.HasPrefix(k, session.KeyPrefixUser):
			user[k] = v
		case strings.HasPrefix(k, session.KeyPrefixTemp):
			// temp keys are never persisted
		default:
			sess[k] = v
		}
	}
	return app, user, sess
}

// --- session.Session implementation ---

type mapState struct {
	mu sync.RWMutex
	m  map[string]any
}

func (s *mapState) Get(key string) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[key]
	if !ok {
		return nil, session.ErrStateKeyNotExist
	}
	return v, nil
}

func (s *mapState) Set(key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = value
	return nil
}

func (s *mapState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		for k, v := range s.m {
			if !yield(k, v) {
				return
			}
		}
	}
}

type jsonlSession struct {
	id        string
	appName   string
	userID    string
	state     *mapState
	events    []*session.Event
	updatedAt time.Time
}

func (s *jsonlSession) ID() string                { return s.id }
func (s *jsonlSession) AppName() string           { return s.appName }
func (s *jsonlSession) UserID() string            { return s.userID }
func (s *jsonlSession) State() session.State      { return s.state }
func (s *jsonlSession) Events() session.Events    { return &eventList{events: s.events} }
func (s *jsonlSession) LastUpdateTime() time.Time { return s.updatedAt }

type eventList struct{ events []*session.Event }

func (l *eventList) All() iter.Seq[*session.Event] {
	return func(yield func(*session.Event) bool) {
		for _, e := range l.events {
			if !yield(e) {
				return
			}
		}
	}
}
func (l *eventList) Len() int { return len(l.events) }
func (l *eventList) At(i int) *session.Event {
	if i < 0 || i >= len(l.events) {
		return nil
	}
	return l.events[i]
}

// --- session.Service ---

func (s *JSONLSessionStore) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	if req.AppName == "" || req.UserID == "" {
		return nil, fmt.Errorf("agentkit: app_name and user_id are required")
	}
	id := req.SessionID
	if id == "" {
		id = uuid.NewString()
	}
	path, err := s.filePath(req.AppName, req.UserID, id)
	if err != nil {
		return nil, err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()

	if _, err := os.Stat(path); err == nil {
		// Already exists: return it as-is.
		ls, lerr := s.load(req.AppName, req.UserID, id)
		if lerr != nil {
			return nil, lerr
		}
		return &session.CreateResponse{Session: s.toSession(req.AppName, req.UserID, id, ls)}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	meta := jsonlMeta{Agent: req.AppName, ScopeHash: req.UserID, ThreadID: id, CreatedAt: time.Now(), Version: Version}
	metaLine, err := json.Marshal(map[string]any{"_meta": meta})
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, append(metaLine, '\n'), 0o644); err != nil {
		return nil, err
	}
	ls := &loadedSession{meta: meta, state: map[string]any{}}
	appD, userD, sessD := extractStateDeltas(req.State)
	if len(appD) > 0 {
		cur := s.readStateFile(s.appStatePath(req.AppName))
		for k, v := range appD {
			cur[k] = v
		}
		_ = s.writeStateFile(s.appStatePath(req.AppName), cur)
	}
	if len(userD) > 0 {
		cur := s.readStateFile(s.userStatePath(req.AppName, req.UserID))
		for k, v := range userD {
			cur[k] = v
		}
		_ = s.writeStateFile(s.userStatePath(req.AppName, req.UserID), cur)
	}
	for k, v := range sessD {
		ls.state[k] = v
	}
	// Session-level initial state persists as a synthetic delta on
	// the meta record's session: fold it in on load via a state line.
	if len(sessD) > 0 {
		line, err := json.Marshal(map[string]any{"_state": sessD})
		if err == nil {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			if err == nil {
				_, _ = f.Write(append(line, '\n'))
				_ = f.Close()
			}
		}
	}
	return &session.CreateResponse{Session: s.toSession(req.AppName, req.UserID, id, ls)}, nil
}

func (s *JSONLSessionStore) toSession(appName, userID, id string, ls *loadedSession) *jsonlSession {
	merged := s.mergedState(appName, userID, ls.state)
	var updated time.Time
	if len(ls.events) > 0 {
		updated = ls.events[len(ls.events)-1].Timestamp
	} else {
		updated = ls.meta.CreatedAt
	}
	return &jsonlSession{
		id: id, appName: appName, userID: userID,
		state:     &mapState{m: merged},
		events:    append([]*session.Event(nil), ls.events...),
		updatedAt: updated,
	}
}

func (s *JSONLSessionStore) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	if req.AppName == "" || req.UserID == "" || req.SessionID == "" {
		return nil, fmt.Errorf("agentkit: app_name, user_id, session_id are required")
	}
	path, err := s.filePath(req.AppName, req.UserID, req.SessionID)
	if err != nil {
		return nil, err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()
	ls, err := s.loadLocked(req.AppName, req.UserID, req.SessionID)
	if err != nil {
		return nil, err
	}
	sess := s.toSession(req.AppName, req.UserID, req.SessionID, ls)
	events := sess.events
	if req.NumRecentEvents > 0 && len(events) > req.NumRecentEvents {
		events = events[len(events)-req.NumRecentEvents:]
	}
	if !req.After.IsZero() {
		filtered := events[:0]
		for _, e := range events {
			if !e.Timestamp.Before(req.After) {
				filtered = append(filtered, e)
			}
		}
		events = filtered
	}
	sess.events = events
	return &session.GetResponse{Session: sess}, nil
}

// loadLocked loads a session file. load() folds "_meta", "_state"
// and event lines strictly in file order, so an event's state
// delta correctly overrides the initial state written by Create.
func (s *JSONLSessionStore) loadLocked(agentName, scopeHash, threadID string) (*loadedSession, error) {
	return s.load(agentName, scopeHash, threadID)
}

func (s *JSONLSessionStore) List(ctx context.Context, req *session.ListRequest) (*session.ListResponse, error) {
	if req.AppName == "" {
		return nil, fmt.Errorf("agentkit: app_name is required")
	}
	base := filepath.Join(s.root, "sessions", req.AppName)
	var out []session.Session
	scopeDirs, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return &session.ListResponse{}, nil
	}
	if err != nil {
		return nil, err
	}
	for _, sd := range scopeDirs {
		if !sd.IsDir() {
			continue
		}
		if req.UserID != "" && sd.Name() != req.UserID {
			continue
		}
		files, err := os.ReadDir(filepath.Join(base, sd.Name()))
		if err != nil {
			continue
		}
		for _, f := range files {
			name := f.Name()
			if !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			threadID := strings.TrimSuffix(name, ".jsonl")
			ls, err := s.load(req.AppName, sd.Name(), threadID)
			if err != nil {
				continue
			}
			out = append(out, s.toSession(req.AppName, sd.Name(), threadID, ls))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.LastUpdateTime().Equal(b.LastUpdateTime()) {
			return a.LastUpdateTime().Before(b.LastUpdateTime())
		}
		if a.UserID() != b.UserID() {
			return a.UserID() < b.UserID()
		}
		return a.ID() < b.ID()
	})
	return &session.ListResponse{Sessions: out}, nil
}

func (s *JSONLSessionStore) Delete(ctx context.Context, req *session.DeleteRequest) error {
	path, err := s.filePath(req.AppName, req.UserID, req.SessionID)
	if err != nil {
		return err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()
	_ = os.Remove(path)
	if up, err := s.usagePath(req.AppName, req.UserID, req.SessionID); err == nil {
		_ = os.Remove(up)
	}
	return nil
}

func (s *JSONLSessionStore) AppendEvent(ctx context.Context, curSession session.Session, event *session.Event) error {
	if curSession == nil || event == nil {
		return fmt.Errorf("agentkit: session and event are required")
	}
	if event.Partial {
		return nil
	}
	js, ok := curSession.(*jsonlSession)
	if !ok {
		return fmt.Errorf("agentkit: unexpected session type %T", curSession)
	}
	if event.ID == "" {
		event.ID = uuid.NewString()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}
	path, err := s.filePath(js.appName, js.userID, js.id)
	if err != nil {
		return err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()

	// Persist a copy whose state delta has temp: keys trimmed.
	persisted := *event
	if len(event.Actions.StateDelta) > 0 {
		trimmed := map[string]any{}
		for k, v := range event.Actions.StateDelta {
			if !strings.HasPrefix(k, session.KeyPrefixTemp) {
				trimmed[k] = v
			}
		}
		persisted.Actions.StateDelta = trimmed
	}
	line, err := json.Marshal(&persisted)
	if err != nil {
		return fmt.Errorf("agentkit: marshal event: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	// Apply deltas to sidecar app/user state.
	appD, userD, _ := extractStateDeltas(event.Actions.StateDelta)
	if len(appD) > 0 {
		cur := s.readStateFile(s.appStatePath(js.appName))
		for k, v := range appD {
			cur[k] = v
		}
		_ = s.writeStateFile(s.appStatePath(js.appName), cur)
	}
	if len(userD) > 0 {
		cur := s.readStateFile(s.userStatePath(js.appName, js.userID))
		for k, v := range userD {
			cur[k] = v
		}
		_ = s.writeStateFile(s.userStatePath(js.appName, js.userID), cur)
	}

	// Update the live session object in place.
	js.events = append(js.events, event)
	js.updatedAt = event.Timestamp
	for k, v := range event.Actions.StateDelta {
		if !strings.HasPrefix(k, session.KeyPrefixTemp) {
			js.state.m[k] = v
		}
	}
	return nil
}

// --- optional extensions ---

// History returns the stored events of one session (Bab 5).
func (s *JSONLSessionStore) History(ctx context.Context, agentName, scopeHash, threadID string) ([]*session.Event, error) {
	path, err := s.filePath(agentName, scopeHash, threadID)
	if err != nil {
		return nil, err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()
	ls, err := s.load(agentName, scopeHash, threadID)
	if err != nil {
		return nil, err
	}
	return ls.events, nil
}

// SessionUsage returns the cumulative recorded token usage.
func (s *JSONLSessionStore) SessionUsage(ctx context.Context, agentName, scopeHash, threadID string) (int64, error) {
	p, err := s.usagePath(agentName, scopeHash, threadID)
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var u struct {
		TotalTokens int64 `json:"totalTokens"`
	}
	if err := json.Unmarshal(data, &u); err != nil {
		return 0, err
	}
	return u.TotalTokens, nil
}

// RecordSessionUsage stores the cumulative token usage of a session.
func (s *JSONLSessionStore) RecordSessionUsage(ctx context.Context, agentName, scopeHash, threadID string, totalTokens int64) error {
	p, err := s.usagePath(agentName, scopeHash, threadID)
	if err != nil {
		return err
	}
	return s.writeStateFile(p, map[string]any{"totalTokens": totalTokens})
}

// ReplaceEvents atomically rewrites a session file with new events
// (autocompact, Bab 5). The meta record is preserved.
func (s *JSONLSessionStore) ReplaceEvents(ctx context.Context, agentName, scopeHash, threadID string, events []*session.Event) error {
	path, err := s.filePath(agentName, scopeHash, threadID)
	if err != nil {
		return err
	}
	l := s.lockFor(path)
	l.Lock()
	defer l.Unlock()
	ls, err := s.load(agentName, scopeHash, threadID)
	if err != nil {
		return err
	}
	var b strings.Builder
	metaLine, _ := json.Marshal(map[string]any{"_meta": ls.meta})
	b.Write(metaLine)
	b.WriteByte('\n')
	// Preserve the full folded session-level state (plan, loaded
	// skills, workspace pin) across the rewrite: the events that
	// carried its deltas may be among those replaced.
	if len(ls.state) > 0 {
		stateLine, _ := json.Marshal(map[string]any{"_state": ls.state})
		b.Write(stateLine)
		b.WriteByte('\n')
	}
	for _, ev := range events {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
