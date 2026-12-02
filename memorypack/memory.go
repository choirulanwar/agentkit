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

// Entry is one memory record.
type Entry struct {
	ID        string    `json:"id"`
	Layer     string    `json:"layer"`
	Text      string    `json:"text"`
	Tags      []string  `json:"tags,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// Memory is the pluggable long-term memory interface (Bab 9.3).
// Hosts may back it with anything; FileStore is the bundled
// minimal implementation.
type Memory interface {
	Store(ctx context.Context, e Entry) (Entry, error)
	Search(ctx context.Context, query string, limit int) ([]Entry, error)
	List(ctx context.Context, layer string) ([]Entry, error)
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
	if limit <= 0 {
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
	out := make([]Entry, 0, limit)
	for _, h := range hits {
		if len(out) >= limit {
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
// is on: memory_store and memory_search.
func Tools(m Memory) ([]tool.Tool, error) {
	store, err := functiontool.New(functiontool.Config{
		Name:        "memory_store",
		Description: "Store a long-term memory entry (layer: identity|episodes|facts|procedures).",
	}, func(ctx agent.Context, args storeArgs) (map[string]any, error) {
		e, err := m.Store(ctx, Entry{Layer: args.Layer, Text: args.Text, Tags: args.Tags})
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
		hits, err := m.Search(ctx, args.Query, args.Limit)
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
