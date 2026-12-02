// Command chat-host is the minimal general web-chat host of
// Bab 10(a): it constructs a Kit over a root directory, mounts
// Kit.Handler() (AG-UI over HTTP/SSE) on its own mux, and serves a
// tiny index page explaining how to talk to it.
//
// Usage:
//
//	go run ./examples/chat-host -root ~/.agents -addr :8080
//
// Then POST an AG-UI RunAgentInput to /agui/run_sse with headers
// X-Agentkit-Agent: <agent name> and X-Agentkit-Scope: <scope id>.
// Configure a real provider in <root>/config.json first — without
// one, runs fail with a provider error (this example has no stub).
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"

	"github.com/choirulanwar/agentkit"
)

// buildHandler constructs the host's HTTP handler around a Kit.
// It is factored out so tests (and other hosts) can mount the same
// shape under httptest.
func buildHandler(kit *agentkit.Kit) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/agui/", kit.Handler())
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		names := make([]string, 0)
		for _, a := range kit.Agents() {
			names = append(names, a.Name)
		}
		fmt.Fprintf(w, `<!doctype html><title>agentkit chat-host</title>
<h1>agentkit chat-host</h1>
<p>Agents in this root: %v</p>
<p>POST an AG-UI <code>RunAgentInput</code> JSON body to
<code>/agui/run_sse</code> with headers
<code>X-Agentkit-Agent</code> and <code>X-Agentkit-Scope</code>.</p>`, names)
	})
	return mux
}

func main() {
	root := flag.String("root", "", "agentkit root (default ~/.agents)")
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()

	kit, err := agentkit.New(context.Background(), agentkit.Config{Root: *root})
	if err != nil {
		log.Fatalf("agentkit.New: %v", err)
	}
	defer kit.Close()
	log.Printf("chat-host serving %d agent(s) on %s", len(kit.Agents()), *addr)
	log.Fatal(http.ListenAndServe(*addr, buildHandler(kit)))
}
