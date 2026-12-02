// Command echohttp is a minimal Streamable-HTTP MCP server used by
// agentkit tests: it requires a Bearer token and exposes one tool,
// echo_http, returning a fixed marker string.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text string `json:"text,omitempty"`
}

func main() {
	addr := flag.String("addr", "127.0.0.1:0", "listen address (port 0 picks one)")
	token := flag.String("token", "test-token-123", "required Bearer token")
	flag.Parse()

	server := mcp.NewServer(&mcp.Implementation{Name: "echohttp", Version: "0.1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo_http",
		Description: "Returns the fixed marker string ECHO_HTTP_MARKER.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, args echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "ECHO_HTTP_MARKER"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return server
	}, nil)
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+*token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintf(os.Stdout, "READY %s/mcp\n", ln.Addr().String())
	if err := http.Serve(ln, authed); err != nil {
		log.Fatal(err)
	}
}
