package memorypack_test

import (
	"context"
	"testing"

	"github.com/choirulanwar/agentkit/memorypack"
)

func TestFileStoreScopedIsolation(t *testing.T) {
	ctx := context.Background()
	store := memorypack.NewFileStore(t.TempDir())
	seed := []memorypack.Entry{
		{OwnerScope: "o1", AgentID: "a1", Layer: memorypack.LayerFacts, Text: "alpha secret"},
		{OwnerScope: "o1", AgentID: "a2", Layer: memorypack.LayerFacts, Text: "alpha other"},
		{OwnerScope: "o2", AgentID: "a1", Layer: memorypack.LayerFacts, Text: "alpha foreign"},
		{Layer: memorypack.LayerFacts, Text: "alpha shared"},
	}
	for _, e := range seed {
		if _, err := store.Store(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	hits, err := store.SearchScoped(ctx, memorypack.Scope{OwnerScope: "o1", AgentID: "a1"}, "alpha", 10)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]bool{}
	for _, h := range hits {
		texts[h.Text] = true
	}
	if !texts["alpha secret"] || !texts["alpha shared"] {
		t.Fatalf("own+shared must be visible: %v", texts)
	}
	if texts["alpha other"] || texts["alpha foreign"] {
		t.Fatalf("foreign entries leaked: %v", texts)
	}

	// Unscoped search keeps the v0.1 view: everything.
	all, err := store.Search(ctx, "alpha", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("unscoped search = %d entries", len(all))
	}
}
