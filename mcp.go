package agentkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/mcptoolset"
)

// MCPServerDef is one server of the global MCP directory (Bab 3.3).
type MCPServerDef struct {
	Name    string            `json:"-"`
	Type    string            `json:"type"` // "http" | "stdio" (http inferred from url when empty)
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

// MCPDirectory is the parsed mcp.json.
type MCPDirectory struct {
	Servers []MCPServerDef
}

// LoadMCPDirectory reads <root>/mcp.json in the common "mcpServers"
// shape (Bab 3.3). A missing file yields an empty directory.
func LoadMCPDirectory(root string) (*MCPDirectory, error) {
	dir := &MCPDirectory{}
	data, err := os.ReadFile(filepath.Join(root, "mcp.json"))
	if os.IsNotExist(err) {
		return dir, nil
	}
	if err != nil {
		return nil, fmt.Errorf("agentkit: read mcp.json: %w", err)
	}
	var raw struct {
		Servers map[string]MCPServerDef `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("agentkit: parse mcp.json: %w", err)
	}
	names := make([]string, 0, len(raw.Servers))
	for n := range raw.Servers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := raw.Servers[n]
		s.Name = n
		if s.Type == "" {
			if s.URL != "" {
				s.Type = "http"
			} else {
				s.Type = "stdio"
			}
		}
		dir.Servers = append(dir.Servers, s)
	}
	return dir, nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnvRefs expands ${VAR} references from the host environment
// (Bab 3.3). Unknown variables expand to empty.
func expandEnvRefs(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(m string) string {
		return os.Getenv(envRef.FindStringSubmatch(m)[1])
	})
}

// transport builds the MCP transport for one server definition.
func (s MCPServerDef) transport() (mcp.Transport, error) {
	switch s.Type {
	case "stdio":
		if s.Command == "" {
			return nil, fmt.Errorf("stdio server %q has no command", s.Name)
		}
		args := make([]string, len(s.Args))
		for i, a := range s.Args {
			args[i] = expandEnvRefs(a)
		}
		cmd := exec.Command(expandEnvRefs(s.Command), args...)
		env := os.Environ()
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+expandEnvRefs(s.Env[k]))
		}
		cmd.Env = env
		cmd.Stderr = os.Stderr
		return &mcp.CommandTransport{Command: cmd}, nil
	case "http":
		if s.URL == "" {
			return nil, fmt.Errorf("http server %q has no url", s.Name)
		}
		headers := map[string]string{}
		for k, v := range s.Headers {
			headers[k] = expandEnvRefs(v)
		}
		hc := &http.Client{Transport: headerRoundTripper{base: http.DefaultTransport, headers: headers}}
		return &mcp.StreamableClientTransport{Endpoint: expandEnvRefs(s.URL), HTTPClient: hc}, nil
	default:
		return nil, fmt.Errorf("unknown transport type %q", s.Type)
	}
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t headerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	for k, v := range t.headers {
		r.Header.Set(k, v)
	}
	return t.base.RoundTrip(r)
}

// MCPStatus reports the outcome of building one server's toolset.
type MCPStatus struct {
	Name      string
	ToolCount int
	Tools     []string
	Err       error
}

// ToolNamePrefix sanitizes a server name into the mcptoolset prefix;
// tools surface as <prefix>_<tool>.
func ToolNamePrefix(serverName string) string {
	return strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(serverName)
}

// buildMCPToolsets connects every server in the directory and
// returns one toolset per reachable server. A server that fails its
// connect probe is skipped and recorded — never fatal (Bab 6.3).
// The probe is bounded so a dead server cannot hang assembly.
func (d *MCPDirectory) buildMCPToolsets(ctx context.Context) ([]tool.Toolset, []MCPStatus) {
	var toolsets []tool.Toolset
	var statuses []MCPStatus
	for _, srv := range d.Servers {
		st := MCPStatus{Name: srv.Name}
		tr, err := srv.transport()
		if err != nil {
			st.Err = err
			statuses = append(statuses, st)
			continue
		}
		ts, err := mcptoolset.New(mcptoolset.Config{Transport: tr, ToolNamePrefix: ToolNamePrefix(srv.Name)})
		if err != nil {
			st.Err = err
			statuses = append(statuses, st)
			continue
		}
		tools, err := probeMCPTools(ctx, srv)
		if err != nil {
			st.Err = fmt.Errorf("connect probe failed: %w", err)
			statuses = append(statuses, st)
			continue
		}
		st.Tools = tools
		st.ToolCount = len(tools)
		toolsets = append(toolsets, ts)
		statuses = append(statuses, st)
	}
	return toolsets, statuses
}

// probeMCPTools connects with a raw MCP client and lists tool
// names, bounded at 15s per server.
func probeMCPTools(ctx context.Context, srv MCPServerDef) ([]string, error) {
	tr, err := srv.transport()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "agentkit-probe", Version: Version}, nil)
	session, err := client.Connect(ctx, tr, nil)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	res, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(res.Tools))
	for _, t := range res.Tools {
		names = append(names, t.Name)
	}
	sort.Strings(names)
	return names, nil
}
