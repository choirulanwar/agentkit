package agentkit_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/choirulanwar/agentkit"
)

// startPromptMCPServer serves an in-process Streamable-HTTP MCP
// server with two prompts: short-drama (required topic arg,
// optional style arg, mixed text/image/resource messages) and
// greeting (no args). pageSize 1 forces prompts/list pagination.
func startPromptMCPServer(t *testing.T, pageSize int) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "promptstub", Version: "0.1.0"},
		&mcp.ServerOptions{PageSize: pageSize})
	server.AddPrompt(&mcp.Prompt{
		Name:        "short-drama",
		Description: "Susun drama pendek dari sebuah topik.",
		Arguments: []*mcp.PromptArgument{
			{Name: "topic", Description: "Topik drama", Required: true},
			{Name: "style", Description: "Gaya visual"},
		},
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		topic := req.Params.Arguments["topic"]
		if topic == "" {
			return nil, fmt.Errorf("missing required argument: topic")
		}
		style := req.Params.Arguments["style"]
		if style == "" {
			style = "sinematik"
		}
		return &mcp.GetPromptResult{
			Description: "Drama pendek: " + topic,
			Messages: []*mcp.PromptMessage{
				{Role: "user", Content: &mcp.TextContent{
					Text: fmt.Sprintf("Buat drama pendek tentang %s dengan gaya %s.", topic, style),
				}},
				{Role: "assistant", Content: &mcp.ImageContent{
					Data: []byte{0x89, 0x50}, MIMEType: "image/png",
				}},
				{Role: "user", Content: &mcp.EmbeddedResource{
					Resource: &mcp.ResourceContents{URI: "stub://brief", MIMEType: "text/plain", Text: "brief rahasia"},
				}},
				{Role: "user", Content: &mcp.ResourceLink{
					URI: "stub://storyboard", Name: "storyboard",
				}},
			},
		}, nil
	})
	server.AddPrompt(&mcp.Prompt{
		Name:        "greeting",
		Description: "Sapaan pembuka.",
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
			{Role: "user", Content: &mcp.TextContent{Text: "Halo!"}},
		}}, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

// startToolOnlyMCPServer serves an MCP server with a tool but no
// prompts (so no prompts capability is advertised).
func startToolOnlyMCPServer(t *testing.T) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "toolstub", Version: "0.1.0"}, nil)
	type args struct{}
	mcp.AddTool(server, &mcp.Tool{Name: "ping", Description: "Ping."},
		func(ctx context.Context, req *mcp.CallToolRequest, _ args) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

func httpServerDef(name, url string) agentkit.MCPServerDef {
	return agentkit.MCPServerDef{Name: name, Type: "http", URL: url}
}

// v0.2.5: prompts/list surfaces server name, description and
// arguments (paginated), prompts/get substitutes arguments and
// renders non-text content as placeholders.
func TestMCPPromptsListAndGet(t *testing.T) {
	dir := &agentkit.MCPDirectory{Servers: []agentkit.MCPServerDef{
		httpServerDef("higgs", startPromptMCPServer(t, 1)), // page size 1: pagination
	}}
	prompts, statuses := dir.Prompts(context.Background())
	if len(statuses) != 1 || statuses[0].Name != "higgs" || statuses[0].Err != nil {
		t.Fatalf("statuses = %+v, want one clean higgs status", statuses)
	}
	if statuses[0].PromptCount != 2 || strings.Join(statuses[0].Prompts, ",") != "greeting,short-drama" {
		t.Fatalf("status prompt fields = %d %v, want 2 [greeting short-drama]", statuses[0].PromptCount, statuses[0].Prompts)
	}
	if len(prompts) != 2 {
		t.Fatalf("prompts = %+v, want 2", prompts)
	}
	// Sorted by name within the server.
	if prompts[0].Name != "greeting" || prompts[1].Name != "short-drama" {
		t.Fatalf("prompt order = %s,%s, want greeting,short-drama", prompts[0].Name, prompts[1].Name)
	}
	drama := prompts[1]
	if drama.Server != "higgs" || drama.Description != "Susun drama pendek dari sebuah topik." {
		t.Fatalf("short-drama = %+v, want server higgs with description", drama)
	}
	if len(drama.Arguments) != 2 ||
		drama.Arguments[0] != (agentkit.MCPPromptArgument{Name: "topic", Description: "Topik drama", Required: true}) ||
		drama.Arguments[1] != (agentkit.MCPPromptArgument{Name: "style", Description: "Gaya visual"}) {
		t.Fatalf("short-drama arguments = %+v", drama.Arguments)
	}

	messages, err := dir.GetPrompt(context.Background(), "higgs", "short-drama",
		map[string]string{"topic": "kucing hilang", "style": "noir"})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	want := []agentkit.MCPPromptMessage{
		{Role: "user", Text: "Buat drama pendek tentang kucing hilang dengan gaya noir."},
		{Role: "assistant", Text: "[image content omitted (image/png)]"},
		{Role: "user", Text: "[embedded resource omitted: stub://brief]"},
		{Role: "user", Text: "[resource link omitted: stub://storyboard]"},
	}
	if len(messages) != len(want) {
		t.Fatalf("messages = %+v, want %+v", messages, want)
	}
	for i := range want {
		if messages[i] != want[i] {
			t.Fatalf("message %d = %+v, want %+v", i, messages[i], want[i])
		}
	}
	// Embedded resource text must not leak into the rendering.
	for _, m := range messages {
		if strings.Contains(m.Text, "brief rahasia") {
			t.Fatalf("embedded resource text inlined: %+v", m)
		}
	}

	// Missing required argument: the server's error surfaces,
	// wrapped with server and prompt names.
	if _, err := dir.GetPrompt(context.Background(), "higgs", "short-drama", nil); err == nil ||
		!strings.Contains(err.Error(), "missing required argument: topic") ||
		!strings.Contains(err.Error(), `"short-drama"`) || !strings.Contains(err.Error(), `"higgs"`) {
		t.Fatalf("GetPrompt missing arg err = %v", err)
	}
	// Unknown prompt on a known server.
	if _, err := dir.GetPrompt(context.Background(), "higgs", "nope", nil); err == nil {
		t.Fatal("GetPrompt unknown prompt: want error, got nil")
	}
	// Unknown server.
	if _, err := dir.GetPrompt(context.Background(), "ghost", "short-drama", nil); err == nil ||
		!strings.Contains(err.Error(), `unknown MCP server "ghost"`) {
		t.Fatalf("GetPrompt unknown server err = %v", err)
	}
}

// v0.2.5: a down server is isolated — other servers' prompts
// still return, with the failure recorded in its status.
func TestMCPPromptsDownServerIsolated(t *testing.T) {
	down := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return nil }, nil))
	downURL := down.URL
	down.Close() // connection refused from here on

	dir := &agentkit.MCPDirectory{Servers: []agentkit.MCPServerDef{
		httpServerDef("down", downURL),
		httpServerDef("higgs", startPromptMCPServer(t, 0)),
		httpServerDef("toolsonly", startToolOnlyMCPServer(t)),
	}}
	prompts, statuses := dir.Prompts(context.Background())
	if len(prompts) != 2 {
		t.Fatalf("prompts = %+v, want the 2 higgs prompts despite the down server", prompts)
	}
	for _, p := range prompts {
		if p.Server != "higgs" {
			t.Fatalf("prompt from unexpected server: %+v", p)
		}
	}
	if len(statuses) != 3 {
		t.Fatalf("statuses = %+v, want 3", statuses)
	}
	byName := map[string]agentkit.MCPStatus{}
	for _, st := range statuses {
		byName[st.Name] = st
	}
	if byName["down"].Err == nil || byName["down"].PromptCount != 0 {
		t.Fatalf("down status = %+v, want Err set and no prompts", byName["down"])
	}
	if byName["higgs"].Err != nil || byName["higgs"].PromptCount != 2 {
		t.Fatalf("higgs status = %+v, want clean with 2 prompts", byName["higgs"])
	}
	if byName["toolsonly"].Err != nil || byName["toolsonly"].PromptCount != 0 {
		t.Fatalf("toolsonly status = %+v, want clean with 0 prompts", byName["toolsonly"])
	}
}

// v0.2.5: servers without the prompts capability (HTTP tool-only
// and the stdio echomcp fixture) yield empty, not error; expanding
// a prompt on one is a clear error.
func TestMCPPromptsNoPromptsServer(t *testing.T) {
	dir := &agentkit.MCPDirectory{Servers: []agentkit.MCPServerDef{
		httpServerDef("toolsonly", startToolOnlyMCPServer(t)),
		{Name: "echo", Type: "stdio", Command: filepath.Join(testBinDir, "echomcp")},
	}}
	prompts, statuses := dir.Prompts(context.Background())
	if len(prompts) != 0 {
		t.Fatalf("prompts = %+v, want none", prompts)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %+v, want 2", statuses)
	}
	for _, st := range statuses {
		if st.Err != nil || st.PromptCount != 0 {
			t.Fatalf("status %s = %+v, want clean empty", st.Name, st)
		}
	}
	if _, err := dir.GetPrompt(context.Background(), "toolsonly", "anything", nil); err == nil ||
		!strings.Contains(err.Error(), "does not support prompts") {
		t.Fatalf("GetPrompt on promptless server err = %v", err)
	}
}

// v0.2.5: empty and nil directories are safe.
func TestMCPPromptsEmptyDirectory(t *testing.T) {
	for _, dir := range []*agentkit.MCPDirectory{{}, nil} {
		prompts, statuses := dir.Prompts(context.Background())
		if len(prompts) != 0 || len(statuses) != 0 {
			t.Fatalf("Prompts on empty directory = %v, %v", prompts, statuses)
		}
		if _, err := dir.GetPrompt(context.Background(), "higgs", "short-drama", nil); err == nil ||
			!strings.Contains(err.Error(), `unknown MCP server "higgs"`) {
			t.Fatalf("GetPrompt on empty directory err = %v", err)
		}
	}
}
