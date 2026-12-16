package agentkit_test

import (
	"strings"
	"testing"

	"github.com/choirulanwar/agentkit"
)

// Streaming (v0.2.3): Run must ask ADK for SSE streaming, partial
// deltas must reach the consumer as they arrive, the final
// aggregated event must not duplicate them, thought parts must
// not leak, and TextStart/TextEnd fire exactly once.
func TestRunStreamsPartialDeltasExactlyOnce(t *testing.T) {
	root := copyFixtureRoot(t)
	chunks := []string{"Halo ", "bro, ", "ini ", "streaming."}
	stub := &stubModel{StreamChunks: chunks}
	kit, _ := newStubKit(t, root, stub, nil)
	alpha := mustAgent(t, kit, "alpha")

	events, err := runCollect(t, alpha, agentkit.RunRequest{ScopeID: "s", ThreadID: "t", Message: "halo"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !stub.SawStream {
		t.Fatal("model was not called with stream=true; StreamingModeSSE not wired")
	}
	var starts, ends int
	var deltas []string
	for _, ev := range events {
		switch ev.Type {
		case agentkit.EventTextStart:
			starts++
		case agentkit.EventTextEnd:
			ends++
		case agentkit.EventTextContent:
			deltas = append(deltas, ev.Text)
		}
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("TextStart/TextEnd = %d/%d, want 1/1; events=%+v", starts, ends, events)
	}
	if len(deltas) != len(chunks) {
		t.Fatalf("got %d content deltas %q, want %d chunks %q (final aggregate must not re-emit)", len(deltas), deltas, len(chunks), chunks)
	}
	for i := range chunks {
		if deltas[i] != chunks[i] {
			t.Fatalf("delta %d = %q, want %q", i, deltas[i], chunks[i])
		}
	}
	if got, want := finalText(events), strings.Join(chunks, ""); got != want {
		t.Fatalf("accumulated text %q, want %q exactly once", got, want)
	}
	if strings.Contains(finalText(events), "SECRET_THOUGHT") {
		t.Fatal("thought part leaked into visible text")
	}
}
