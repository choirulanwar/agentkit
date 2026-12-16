package agentkit

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Inbound MCP prompts (v0.2.5): a server in the MCP directory may
// offer prompts (prompts/list, prompts/get) in addition to tools.
// Prompts surfaces them so a host can list them (e.g. in a slash
// menu) and GetPrompt expands one on demand.
//
// Security: prompt content is third-party instructions authored by
// the MCP server, not by the user or the host. A host must expand
// a prompt only on explicit user invocation (the user picked it
// from the menu and supplied its arguments) and must never inject
// prompt text into a conversation on its own initiative — the same
// trust boundary as tool descriptions, except the text lands in
// the conversation verbatim.

// MCPPromptArgument is one templating argument of an MCPPrompt.
type MCPPromptArgument struct {
	Name        string
	Description string
	Required    bool
}

// MCPPrompt is one prompt offered by one MCP server. Server is the
// directory name from mcp.json (the key GetPrompt takes), Name is
// the server's own prompt name (e.g. "short-drama").
type MCPPrompt struct {
	Server      string
	Name        string
	Description string
	Arguments   []MCPPromptArgument
}

// MCPPromptMessage is one message of an expanded prompt, rendered
// to text. Role is the server's role verbatim ("user" or
// "assistant" per the MCP spec). Text is the text content as-is;
// non-text content is replaced by a short placeholder naming what
// was omitted, e.g. "[image content omitted (image/png)]",
// "[audio content omitted (audio/wav)]",
// "[embedded resource omitted: <uri>]",
// "[resource link omitted: <uri>]", "[tool use content omitted]",
// "[tool result content omitted]", "[unsupported content omitted]".
// Embedded resource text is deliberately not inlined.
type MCPPromptMessage struct {
	Role string
	Text string
}

// maxMCPPromptPages bounds prompts/list pagination per server; a
// server that keeps handing back cursors past this (or repeats a
// cursor) yields the prompts collected so far plus a status error.
const maxMCPPromptPages = 100

// Prompts lists the prompts offered by every server in the
// directory, grouped by server in directory order and sorted by
// name within a server. It dials each server fresh (bounded by
// mcpDialTimeout per server, sequentially, like the tool probe)
// and follows prompts/list pagination.
//
// Failure isolation: a server that is down or errors contributes
// no prompts and an MCPStatus with Err set; it never fails the
// whole call. If pagination breaks midway, the prompts collected
// so far are returned and Err says the list may be incomplete. A
// server without the prompts capability contributes nothing and
// no error. Statuses carry PromptCount and the prompt names.
//
// There is no caching here: hosts that render a menu should cache
// the result with a TTL instead of dialing every server per open.
//
// Security: see the package note above — list freely, expand only
// on explicit user invocation.
func (d *MCPDirectory) Prompts(ctx context.Context) ([]MCPPrompt, []MCPStatus) {
	if d == nil {
		return nil, nil
	}
	var prompts []MCPPrompt
	statuses := make([]MCPStatus, 0, len(d.Servers))
	for _, srv := range d.Servers {
		st := MCPStatus{Name: srv.Name}
		found, err := listServerPrompts(ctx, srv)
		if err != nil {
			st.Err = err
		}
		for _, p := range found {
			st.Prompts = append(st.Prompts, p.Name)
		}
		st.PromptCount = len(found)
		prompts = append(prompts, found...)
		statuses = append(statuses, st)
	}
	return prompts, statuses
}

// listServerPrompts dials one server and returns its prompts. A
// non-nil error may accompany a partial list (pagination broke
// midway); a connect failure returns no prompts.
func listServerPrompts(ctx context.Context, srv MCPServerDef) ([]MCPPrompt, error) {
	session, ctx, cancel, err := dialMCP(ctx, srv)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer session.Close()
	if known, supported := promptsCapability(session); known && !supported {
		return nil, nil
	}
	var out []MCPPrompt
	seen := map[string]bool{}
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxMCPPromptPages {
			return sortMCPPrompts(out), fmt.Errorf("prompts/list pagination did not terminate after %d pages; list may be incomplete", maxMCPPromptPages)
		}
		res, err := session.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
		if err != nil {
			if page == 0 && isMethodNotFound(err) {
				// Advertised (or unadvertised) capability but no
				// prompts/list method: treat as no prompts.
				return nil, nil
			}
			return sortMCPPrompts(out), fmt.Errorf("prompts/list: %w", err)
		}
		for _, p := range res.Prompts {
			if p == nil {
				continue
			}
			prompt := MCPPrompt{Server: srv.Name, Name: p.Name, Description: p.Description}
			for _, a := range p.Arguments {
				if a == nil {
					continue
				}
				prompt.Arguments = append(prompt.Arguments, MCPPromptArgument{
					Name: a.Name, Description: a.Description, Required: a.Required,
				})
			}
			out = append(out, prompt)
		}
		if res.NextCursor == "" {
			return sortMCPPrompts(out), nil
		}
		if seen[res.NextCursor] {
			return sortMCPPrompts(out), fmt.Errorf("prompts/list pagination repeated cursor %q; list may be incomplete", res.NextCursor)
		}
		seen[res.NextCursor] = true
		cursor = res.NextCursor
	}
}

func sortMCPPrompts(prompts []MCPPrompt) []MCPPrompt {
	sort.Slice(prompts, func(i, j int) bool { return prompts[i].Name < prompts[j].Name })
	return prompts
}

// GetPrompt expands one prompt: prompts/get on the named server
// with args (may be nil), rendered to text messages (see
// MCPPromptMessage for the placeholder rules). The connection is
// bounded by mcpDialTimeout, which only shortens ctx's deadline.
//
// Errors are explicit: unknown server name, a server without the
// prompts capability, and any server-side failure (unknown prompt,
// missing required argument, ...) wrapped with the server and
// prompt names.
//
// Security: the returned text is third-party instructions. Call
// this only when the user explicitly invoked the prompt.
func (d *MCPDirectory) GetPrompt(ctx context.Context, server, name string, args map[string]string) ([]MCPPromptMessage, error) {
	if name == "" {
		return nil, fmt.Errorf("agentkit: prompt name is empty")
	}
	var srv *MCPServerDef
	if d != nil {
		for i := range d.Servers {
			if d.Servers[i].Name == server {
				srv = &d.Servers[i]
				break
			}
		}
	}
	if srv == nil {
		return nil, fmt.Errorf("agentkit: unknown MCP server %q", server)
	}
	session, ctx, cancel, err := dialMCP(ctx, *srv)
	if err != nil {
		return nil, fmt.Errorf("agentkit: connect MCP server %q: %w", server, err)
	}
	defer cancel()
	defer session.Close()
	if known, supported := promptsCapability(session); known && !supported {
		return nil, fmt.Errorf("agentkit: MCP server %q does not support prompts", server)
	}
	res, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("agentkit: get prompt %q from MCP server %q: %w", name, server, err)
	}
	messages := make([]MCPPromptMessage, 0, len(res.Messages))
	for _, msg := range res.Messages {
		if msg == nil {
			continue
		}
		messages = append(messages, MCPPromptMessage{
			Role: string(msg.Role),
			Text: renderPromptContent(msg.Content),
		})
	}
	return messages, nil
}

// promptsCapability reports whether the initialize result says
// anything about prompts support. known=false (no initialize
// result/capabilities to read) means "try the RPC and see".
func promptsCapability(session *mcp.ClientSession) (known, supported bool) {
	init := session.InitializeResult()
	if init == nil || init.Capabilities == nil {
		return false, false
	}
	return true, init.Capabilities.Prompts != nil
}

func isMethodNotFound(err error) bool {
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeMethodNotFound
}

// renderPromptContent renders one prompt message's content to
// text; non-text content becomes a placeholder (see
// MCPPromptMessage).
func renderPromptContent(content mcp.Content) string {
	switch c := content.(type) {
	case *mcp.TextContent:
		return c.Text
	case *mcp.ImageContent:
		return omittedPlaceholder("image content", c.MIMEType)
	case *mcp.AudioContent:
		return omittedPlaceholder("audio content", c.MIMEType)
	case *mcp.EmbeddedResource:
		uri := ""
		if c.Resource != nil {
			uri = c.Resource.URI
		}
		return omittedPlaceholder("embedded resource", uri)
	case *mcp.ResourceLink:
		return omittedPlaceholder("resource link", c.URI)
	case *mcp.ToolUseContent:
		return "[tool use content omitted]"
	case *mcp.ToolResultContent:
		return "[tool result content omitted]"
	default:
		return "[unsupported content omitted]"
	}
}

// omittedPlaceholder formats "[<what> omitted]" or, with a detail
// (MIME type or URI), "[<what> omitted (<detail>)]" for media and
// "[<what> omitted: <detail>]" for resources.
func omittedPlaceholder(what, detail string) string {
	if detail == "" {
		return "[" + what + " omitted]"
	}
	if what == "embedded resource" || what == "resource link" {
		return "[" + what + " omitted: " + detail + "]"
	}
	return "[" + what + " omitted (" + detail + ")]"
}
