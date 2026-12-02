package main

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/choirulanwar/agentkit"
)

// stubModel answers every prompt with a fixed line.
type stubModel struct{}

func (stubModel) Name() string { return "chat-host-stub" }

func (stubModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{
			TurnComplete: true,
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "CHAT_HOST_STUB_REPLY"}}},
		}, nil)
	}
}

// TestChatHostSmoke builds the host handler exactly like main()
// does, serves it under httptest, checks the index page, and runs
// one AG-UI turn end to end (Bab 12 gate 9a).
func TestChatHostSmoke(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("agents/alpha/SOUL.md", "---\nname: alpha\ndescription: smoke agent\nmodel: default\n---\nYou are ALPHA.\n")
	write("config.json", `{"providers":[{"name":"stub","baseUrl":"http://127.0.0.1:9","protocol":"chat-completions"}],"roles":{"default":{"provider":"stub","model":"stub-default"},"smol":{"provider":"stub","model":"stub-smol"},"slow":{"provider":"stub","model":"stub-slow"},"plan":{"provider":"stub","model":"stub-plan"},"commit":{"provider":"stub","model":"stub-commit"}}}`)

	kit, err := agentkit.New(context.Background(), agentkit.Config{
		Root: root,
		LLMFactory: func(ctx context.Context, provider agentkit.Provider, modelName string) (model.LLM, error) {
			return stubModel{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer kit.Close()

	srv := httptest.NewServer(buildHandler(kit))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("index status %d", resp.StatusCode)
	}
	resp.Body.Close()

	body := map[string]any{
		"threadId": "smoke-thread",
		"runId":    "smoke-run",
		"messages": []map[string]any{{"id": "m1", "role": "user", "content": "hi"}},
	}
	data, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/agui/run_sse", strings.NewReader(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Agentkit-Agent", "alpha")
	req.Header.Set("X-Agentkit-Scope", "smoke")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("run_sse status %d", resp2.StatusCode)
	}
	buf := make([]byte, 1<<20)
	n := 0
	for {
		m, err := resp2.Body.Read(buf[n:])
		n += m
		if err != nil || n >= len(buf) {
			break
		}
	}
	stream := string(buf[:n])
	if !strings.Contains(stream, "RUN_FINISHED") || !strings.Contains(stream, "CHAT_HOST_STUB_REPLY") {
		t.Fatalf("unexpected SSE stream:\n%s", stream)
	}
}
