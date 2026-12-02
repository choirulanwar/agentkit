package codingpack

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// DefaultServers maps a language to its language-server command
// (Bab 9.2). Hosts may override per language on the LSPManager.
var DefaultServers = map[string][]string{
	"go":         {"gopls"},
	"typescript": {"typescript-language-server", "--stdio"},
	"javascript": {"typescript-language-server", "--stdio"},
	"python":     {"pyright-langserver", "--stdio"},
	"rust":       {"rust-analyzer"},
	"java":       {"jdtls"},
}

// LanguageForPath maps a file extension to an LSP language.
func LanguageForPath(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	}
	return ""
}

// Diagnostic is one LSP diagnostic, flattened for tool output.
type Diagnostic struct {
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity int    `json:"severity"`
	Message  string `json:"message"`
	Source   string `json:"source,omitempty"`
}

// LSPManager owns lazily-started language server processes, one
// per (workspace, language).
type LSPManager struct {
	mu       sync.Mutex
	clients  map[string]*lspClient
	Commands map[string][]string // overrides for DefaultServers
}

// NewLSPManager creates a manager; commands may be nil.
func NewLSPManager(commands map[string][]string) *LSPManager {
	if commands == nil {
		commands = map[string][]string{}
	}
	return &LSPManager{clients: map[string]*lspClient{}, Commands: commands}
}

func (m *LSPManager) commandFor(lang string) ([]string, error) {
	if c, ok := m.Commands[lang]; ok {
		return c, nil
	}
	if c, ok := DefaultServers[lang]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("no language server configured for %q", lang)
}

func (m *LSPManager) clientFor(ctx context.Context, wsDir, lang string) (*lspClient, error) {
	key := wsDir + "|" + lang
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[key]; ok && c.alive() {
		return c, nil
	}
	argv, err := m.commandFor(lang)
	if err != nil {
		return nil, err
	}
	c, err := startLSPClient(ctx, argv, wsDir)
	if err != nil {
		return nil, err
	}
	m.clients[key] = c
	return c, nil
}

// Diagnostics opens the file in its language server and returns
// the diagnostics the server publishes for it.
func (m *LSPManager) Diagnostics(ctx context.Context, wsDir, relPath string) ([]Diagnostic, error) {
	lang := LanguageForPath(relPath)
	if lang == "" {
		return nil, fmt.Errorf("no LSP language for %q", relPath)
	}
	c, err := m.clientFor(ctx, wsDir, lang)
	if err != nil {
		return nil, err
	}
	return c.diagnostics(ctx, wsDir, relPath, lang)
}

// Format formats the file via its language server and writes the
// result back. Returns false (no error) when no server applies.
func (m *LSPManager) Format(ctx context.Context, wsDir, relPath string) error {
	lang := LanguageForPath(relPath)
	if lang == "" {
		return nil
	}
	c, err := m.clientFor(ctx, wsDir, lang)
	if err != nil {
		return err
	}
	return c.format(ctx, wsDir, relPath, lang)
}

// Close shuts down all language servers.
func (m *LSPManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		c.close()
	}
	m.clients = map[string]*lspClient{}
}

// --- minimal LSP client (JSON-RPC over stdio) ---

type lspClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	nextID int
	pend   map[int]chan json.RawMessage
	diagMu sync.Mutex
	diags  map[string][]Diagnostic
	diagCh map[string]chan struct{}
	done   chan struct{}
}

func startLSPClient(ctx context.Context, argv []string, dir string) (*lspClient, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start language server %v: %w", argv, err)
	}
	c := &lspClient{
		cmd: cmd, stdin: stdin,
		pend:   map[int]chan json.RawMessage{},
		diags:  map[string][]Diagnostic{},
		diagCh: map[string]chan struct{}{},
		done:   make(chan struct{}),
	}
	go c.readLoop(bufio.NewReader(stdout))
	rootURI := "file://" + dir
	_, err = c.call(ctx, "initialize", map[string]any{
		"processId": nil,
		"rootUri":   rootURI,
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{},
				"formatting":         map[string]any{},
			},
		},
		"workspaceFolders": []map[string]any{{"uri": rootURI, "name": filepath.Base(dir)}},
	})
	if err != nil {
		c.close()
		return nil, fmt.Errorf("lsp initialize: %w", err)
	}
	_ = c.notify("initialized", map[string]any{})
	return c, nil
}

func (c *lspClient) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (c *lspClient) close() {
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

func (c *lspClient) readLoop(r *bufio.Reader) {
	defer close(c.done)
	for {
		body, err := readLSPMessage(r)
		if err != nil {
			return
		}
		var msg struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		if msg.ID != nil && msg.Method == "" {
			c.mu.Lock()
			ch := c.pend[*msg.ID]
			delete(c.pend, *msg.ID)
			c.mu.Unlock()
			if ch != nil {
				if msg.Error != nil {
					ch <- msg.Error
				} else {
					ch <- msg.Result
				}
			}
			continue
		}
		if msg.Method == "textDocument/publishDiagnostics" {
			var p struct {
				URI         string `json:"uri"`
				Diagnostics []struct {
					Range struct {
						Start struct {
							Line      int `json:"line"`
							Character int `json:"character"`
						} `json:"start"`
					} `json:"range"`
					Severity int    `json:"severity"`
					Message  string `json:"message"`
					Source   string `json:"source"`
				} `json:"diagnostics"`
			}
			if err := json.Unmarshal(msg.Params, &p); err == nil {
				ds := make([]Diagnostic, len(p.Diagnostics))
				for i, d := range p.Diagnostics {
					ds[i] = Diagnostic{Line: d.Range.Start.Line + 1, Column: d.Range.Start.Character + 1, Severity: d.Severity, Message: d.Message, Source: d.Source}
				}
				c.diagMu.Lock()
				c.diags[p.URI] = ds
				if ch := c.diagCh[p.URI]; ch != nil {
					close(ch)
					delete(c.diagCh, p.URI)
				}
				c.diagMu.Unlock()
			}
		}
		// Server->client requests are ignored (no id reply needed
		// for the servers targeted here).
	}
}

func readLSPMessage(r *bufio.Reader) ([]byte, error) {
	length := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "content-length:") {
			n, err := strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
			if err != nil {
				return nil, err
			}
			length = n
		}
	}
	if length <= 0 {
		return nil, fmt.Errorf("missing content-length")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (c *lspClient) send(payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n%s", len(data), data)
	return err
}

func (c *lspClient) notify(method string, params any) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *lspClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan json.RawMessage, 1)
	c.pend[id] = ch
	c.mu.Unlock()
	if err := c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		// Error results arrive as the raw error object; surface a
		// generic failure when it has an error shape.
		var probe struct {
			Code int `json:"code"`
		}
		if json.Unmarshal(res, &probe) == nil && probe.Code != 0 {
			return nil, fmt.Errorf("lsp %s error: %s", method, string(res))
		}
		return res, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, fmt.Errorf("language server exited")
	}
}

func fileURI(wsDir, relPath string) string {
	return "file://" + filepath.Join(wsDir, relPath)
}

func (c *lspClient) openFile(ctx context.Context, wsDir, relPath, lang string) (string, string, error) {
	abs := filepath.Join(wsDir, relPath)
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", "", err
	}
	uri := fileURI(wsDir, relPath)
	err = c.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri": uri, "languageId": lang, "version": 1, "text": string(data),
		},
	})
	return uri, string(data), err
}

func (c *lspClient) diagnostics(ctx context.Context, wsDir, relPath, lang string) ([]Diagnostic, error) {
	uri, _, err := c.openFile(ctx, wsDir, relPath, lang)
	if err != nil {
		return nil, err
	}
	c.diagMu.Lock()
	ch := make(chan struct{})
	c.diagCh[uri] = ch
	c.diagMu.Unlock()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		// No diagnostics published: treat as "none reported" only
		// when the server stayed silent; return what we have.
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	return append([]Diagnostic(nil), c.diags[uri]...), nil
}

func (c *lspClient) format(ctx context.Context, wsDir, relPath, lang string) error {
	uri, content, err := c.openFile(ctx, wsDir, relPath, lang)
	if err != nil {
		return err
	}
	res, err := c.call(ctx, "textDocument/formatting", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"options":      map[string]any{"tabSize": 4, "insertSpaces": true},
	})
	if err != nil {
		return err
	}
	var edits []struct {
		Range struct {
			Start struct {
				Line      int `json:"line"`
				Character int `json:"character"`
			} `json:"start"`
			End struct {
				Line      int `json:"line"`
				Character int `json:"character"`
			} `json:"end"`
		} `json:"range"`
		NewText string `json:"newText"`
	}
	if err := json.Unmarshal(res, &edits); err != nil {
		return err
	}
	if len(edits) == 0 {
		return nil
	}
	updated := applyTextEdits(content, edits)
	return os.WriteFile(filepath.Join(wsDir, relPath), []byte(updated), 0o644)
}

// applyTextEdits applies LSP text edits (line/character based) to
// content, processing from the end backwards so offsets stay valid.
func applyTextEdits(content string, edits []struct {
	Range struct {
		Start struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"start"`
		End struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"end"`
	} `json:"range"`
	NewText string `json:"newText"`
}) string {
	lines := strings.Split(content, "\n")
	offset := func(line, ch int) int {
		pos := 0
		for i := 0; i < line && i < len(lines); i++ {
			pos += len(lines[i]) + 1
		}
		return pos + ch
	}
	type edit struct {
		start, end int
		text       string
	}
	es := make([]edit, len(edits))
	for i, e := range edits {
		es[i] = edit{offset(e.Range.Start.Line, e.Range.Start.Character), offset(e.Range.End.Line, e.Range.End.Character), e.NewText}
	}
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		if e.start < 0 || e.end > len(content) || e.start > e.end {
			continue
		}
		content = content[:e.start] + e.text + content[e.end:]
	}
	return content
}

type pathArgs struct {
	Path string `json:"path"`
}

// LSPTools returns the coding pack's LSP tools (Bab 9.2):
// lsp_diagnostics and lsp_format.
func LSPTools(ws WorkspaceFunc, mgr *LSPManager) ([]tool.Tool, error) {
	diag, err := functiontool.New(functiontool.Config{
		Name:        "lsp_diagnostics",
		Description: "Get language-server diagnostics for a workspace file (Go/TS/Python/Rust/Java).",
	}, func(ctx agent.Context, args pathArgs) (map[string]any, error) {
		dir, err := ws(ctx)
		if err != nil {
			return nil, err
		}
		ds, err := mgr.Diagnostics(ctx, dir, args.Path)
		if err != nil {
			return nil, err
		}
		items := make([]any, len(ds))
		for i, d := range ds {
			items[i] = map[string]any{"line": d.Line, "column": d.Column, "severity": d.Severity, "message": d.Message, "source": d.Source}
		}
		return map[string]any{"diagnostics": items, "count": len(ds)}, nil
	})
	if err != nil {
		return nil, err
	}
	format, err := functiontool.New(functiontool.Config{
		Name:        "lsp_format",
		Description: "Format a workspace file with its language server.",
	}, func(ctx agent.Context, args pathArgs) (map[string]any, error) {
		dir, err := ws(ctx)
		if err != nil {
			return nil, err
		}
		if err := mgr.Format(ctx, dir, args.Path); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": args.Path}, nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.Tool{diag, format}, nil
}
