package agentkit

import (
	"testing"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// Converter-level streaming guard: a partial function-call chunk
// plus the final aggregated event (same event ID, full text, same
// call) must yield the text suffix once and the tool call once.
func TestEventConverterStreamingDedupe(t *testing.T) {
	conv := &eventConverter{}
	mk := func(partial bool, parts ...*genai.Part) *session.Event {
		ev := &session.Event{ID: "ev1"}
		ev.Partial = partial
		ev.Content = &genai.Content{Role: genai.RoleModel, Parts: parts}
		return ev
	}
	call := &genai.FunctionCall{ID: "call1", Name: "write", Args: map[string]any{"x": 1}}
	var out []Event
	out = append(out, conv.convert(mk(true, &genai.Part{Text: "cek "}))...)
	out = append(out, conv.convert(mk(true, &genai.Part{FunctionCall: call}))...)
	// Final aggregate: full text extends the streamed prefix by
	// "dulu", and repeats the call.
	out = append(out, conv.convert(mk(false,
		&genai.Part{Text: "cek dulu"},
		&genai.Part{FunctionCall: call},
	))...)
	// A repeated final (defensive) must not re-emit anything.
	out = append(out, conv.convert(mk(false,
		&genai.Part{Text: "cek dulu"},
		&genai.Part{FunctionCall: call},
	))...)

	var text string
	var starts, ends, toolStarts int
	for _, ev := range out {
		switch ev.Type {
		case EventTextStart:
			starts++
		case EventTextEnd:
			ends++
		case EventTextContent:
			text += ev.Text
		case EventToolCallStart:
			toolStarts++
		}
	}
	if text != "cek dulu" {
		t.Fatalf("text %q, want %q exactly once", text, "cek dulu")
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("TextStart/TextEnd = %d/%d, want 1/1", starts, ends)
	}
	if toolStarts != 1 {
		t.Fatalf("tool call starts = %d, want 1", toolStarts)
	}
}
