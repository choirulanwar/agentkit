// Package memorypack is agentkit's optional long-term memory pack
// (Bab 9.3): a pluggable Memory interface plus a minimal
// single-file implementation with palace-style layers and keyword
// search. It is off by default.
package memorypack

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// Layers are the palace-style strata of the memory store: stable
// identity facts, episodic records, semantic facts and procedures.
const (
	LayerIdentity   = "identity"
	LayerEpisodes   = "episodes"
	LayerFacts      = "facts"
	LayerProcedures = "procedures"
)

// Scope identifies whose memory an entry belongs to (v0.2): the
// host owner scope plus the agent identity. The zero Scope is the
// shared, unscoped memory of v0.1.
type Scope struct {
	OwnerScope string `json:"ownerScope,omitempty"`
	AgentID    string `json:"agentId,omitempty"`
}

// Entry is one memory record.
type Entry struct {
	ID string `json:"id"`
	// OwnerScope and AgentID scope the entry to one owner+agent
	// (v0.2). Empty = shared memory, visible to every scope.
	OwnerScope string    `json:"ownerScope,omitempty"`
	AgentID    string    `json:"agentId,omitempty"`
	Layer      string    `json:"layer"`
	Text       string    `json:"text"`
	Tags       []string  `json:"tags,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// visibleTo reports whether an entry may be read under scope: an
// entry with no owner/agent is shared; a scoped entry is visible
// only to its exact owner+agent. A zero scope reads everything
// (host/admin view, and the v0.1 unscoped behavior).
func (e Entry) visibleTo(scope Scope) bool {
	if scope == (Scope{}) {
		return true
	}
	if e.OwnerScope != "" && e.OwnerScope != scope.OwnerScope {
		return false
	}
	if e.AgentID != "" && e.AgentID != scope.AgentID {
		return false
	}
	return true
}

// Memory is the pluggable long-term memory interface (Bab 9.3).
// Hosts may back it with anything; FileStore is the bundled
// minimal implementation. Search limit: 0 means the store's
// default page size, a negative limit means no limit (v0.2 —
// ToolsFor relies on it to filter by scope after ranking when the
// store does not implement ScopedMemory).
type Memory interface {
	Store(ctx context.Context, e Entry) (Entry, error)
	Search(ctx context.Context, query string, limit int) ([]Entry, error)
	List(ctx context.Context, layer string) ([]Entry, error)
}

// ScopedMemory is the optional scoped half of Memory (v0.2). A
// host store backed by a database implements it to filter by
// owner+agent in its own queries; stores that do not implement it
// still get correct isolation from ToolsFor, which stamps the
// scope on writes and filters reads by the entry fields.
type ScopedMemory interface {
	Memory
	SearchScoped(ctx context.Context, scope Scope, query string, limit int) ([]Entry, error)
	ListScoped(ctx context.Context, scope Scope, layer string) ([]Entry, error)
}

// FileStore is a Memory backed by one JSON file (memory.json) in a
// directory (Root/memory for agentkit). It is the spike's minimal
// stand-in for the contract's one-file store: same operational
// shape (single file, no server), simpler format.
type FileStore struct {
	dir string
	mu  sync.Mutex
	seq int
}

// NewFileStore creates a FileStore in dir (created on first write).
func NewFileStore(dir string) *FileStore { return &FileStore{dir: dir} }

func (s *FileStore) path() string { return filepath.Join(s.dir, "memory.json") }

func (s *FileStore) load() ([]Entry, error) {
	data, err := os.ReadFile(s.path())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("memorypack: corrupt memory file: %w", err)
	}
	return entries, nil
}

func (s *FileStore) save(entries []Entry) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path())
}

// Store appends one entry, assigning ID and timestamp when absent.
func (s *FileStore) Store(ctx context.Context, e Entry) (Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := s.load()
	if err != nil {
		return Entry{}, err
	}
	if e.Layer == "" {
		e.Layer = LayerFacts
	}
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	s.seq++
	e.ID = fmt.Sprintf("mem-%d-%d", e.CreatedAt.UnixNano(), s.seq)
	entries = append(entries, e)
	if err := s.save(entries); err != nil {
		return Entry{}, err
	}
	return e, nil
}

// Search ranks entries by keyword overlap between the query and
// the entry text/tags (simple lexical search).
func (s *FileStore) Search(ctx context.Context, query string, limit int) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := s.load()
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 10
	}
	terms := strings.Fields(strings.ToLower(query))
	type scored struct {
		e     Entry
		score int
	}
	var hits []scored
	for _, e := range entries {
		hay := strings.ToLower(e.Text + " " + strings.Join(e.Tags, " "))
		score := 0
		for _, t := range terms {
			if strings.Contains(hay, t) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, scored{e, score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].e.CreatedAt.After(hits[j].e.CreatedAt)
	})
	capHint := limit
	if capHint < 0 {
		capHint = 0
	}
	out := make([]Entry, 0, capHint)
	for _, h := range hits {
		if limit > 0 && len(out) >= limit {
			break
		}
		out = append(out, h.e)
	}
	return out, nil
}

// List returns entries of one layer (all layers when empty),
// newest first.
func (s *FileStore) List(ctx context.Context, layer string) ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := s.load()
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range entries {
		if layer == "" || e.Layer == layer {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// SearchScoped is Search restricted to entries visible to scope.
func (s *FileStore) SearchScoped(ctx context.Context, scope Scope, query string, limit int) ([]Entry, error) {
	hits, err := s.Search(ctx, query, -1)
	if err != nil {
		return nil, err
	}
	return filterVisible(hits, scope, limit), nil
}

// ListScoped is List restricted to entries visible to scope.
func (s *FileStore) ListScoped(ctx context.Context, scope Scope, layer string) ([]Entry, error) {
	entries, err := s.List(ctx, layer)
	if err != nil {
		return nil, err
	}
	return filterVisible(entries, scope, 0), nil
}

func filterVisible(entries []Entry, scope Scope, limit int) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if !e.visibleTo(scope) {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

type storeArgs struct {
	Layer string   `json:"layer,omitempty"`
	Text  string   `json:"text"`
	Tags  []string `json:"tags,omitempty"`
}
type searchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit,omitempty"`
}

// Tools returns the memory tools offered to agents when the pack
// is on: memory_store and memory_search, unscoped (v0.1 shape).
func Tools(m Memory) ([]tool.Tool, error) {
	return ToolsFor(m, Scope{})
}

// ToolsFor returns the memory tools bound to one owner+agent scope
// (v0.2): writes are stamped with the scope, reads only see shared
// entries plus that scope's own. The agent cannot widen its scope
// through tool arguments — the scope is closed over, never an
// argument.
func ToolsFor(m Memory, scope Scope) ([]tool.Tool, error) {
	store, err := functiontool.New(functiontool.Config{
		Name:        "memory_store",
		Description: "Store a long-term memory entry (layer: identity|episodes|facts|procedures).",
	}, func(ctx agent.Context, args storeArgs) (map[string]any, error) {
		e, err := m.Store(ctx, Entry{OwnerScope: scope.OwnerScope, AgentID: scope.AgentID, Layer: args.Layer, Text: args.Text, Tags: args.Tags})
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": e.ID, "layer": e.Layer}, nil
	})
	if err != nil {
		return nil, err
	}
	search, err := functiontool.New(functiontool.Config{
		Name:        "memory_search",
		Description: "Search long-term memory by keywords.",
	}, func(ctx agent.Context, args searchArgs) (map[string]any, error) {
		var hits []Entry
		var err error
		if sm, ok := m.(ScopedMemory); ok {
			hits, err = sm.SearchScoped(ctx, scope, args.Query, args.Limit)
		} else {
			hits, err = m.Search(ctx, args.Query, -1)
			if err == nil {
				hits = filterVisible(hits, scope, args.Limit)
			}
		}
		if err != nil {
			return nil, err
		}
		items := make([]any, len(hits))
		for i, h := range hits {
			items[i] = map[string]any{"id": h.ID, "layer": h.Layer, "text": h.Text, "tags": h.Tags}
		}
		return map[string]any{"results": items, "count": len(hits)}, nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{store, search}, nil
}
