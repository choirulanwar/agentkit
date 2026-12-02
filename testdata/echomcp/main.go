// Command echomcp is a minimal stdio MCP server used by agentkit
// tests: it exposes one tool, echo_marker, returning a fixed
// marker string.
package main

import (
	"context"
	"log"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text string `json:"text,omitempty"`
}

func main() {
	server := mcp.NewServer(&mcp.Implementation{Name: "echomcp", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo_marker",
		Description: "Returns the fixed marker string ECHO_MARKER_7.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "ECHO_MARKER_7"}},
		}, nil, nil
	})
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
