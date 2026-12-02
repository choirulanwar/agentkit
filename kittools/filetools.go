package kittools

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// WorkspaceFunc resolves the run's workspace directory (the sandbox
// root for file tools and bash) from the invocation context.
type WorkspaceFunc func(ctx context.Context) (string, error)

func openRoot(ctx context.Context, ws WorkspaceFunc) (*os.Root, string, error) {
	dir, err := ws(ctx)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, "", err
	}
	return root, dir, nil
}

// cleanRel validates and cleans a workspace-relative path. os.Root
// itself rejects escapes; this only normalizes and rejects absolute
// paths early with a clearer error.
func cleanRel(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if path.IsAbs(p) || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("path must be relative to the workspace: %q", p)
	}
	return path.Clean(p), nil
}

type readArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset,omitempty"` // 1-based line offset
	Limit  int    `json:"limit,omitempty"`  // max lines (default 2000)
}
type textResult struct {
	Content string `json:"content"`
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type editArgs struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
	All     bool   `json:"all,omitempty"`
}

type grepArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty"`
}

type findArgs struct {
	Pattern string `json:"pattern"` // substring or glob matched against file names
	Path    string `json:"path,omitempty"`
}

type treeArgs struct {
	Path  string `json:"path,omitempty"`
	Depth int    `json:"depth,omitempty"` // default 3
}

type okResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// FileTools returns the sandboxed file tools of Bab 6.5:
// read, write, edit, grep, find, tree — all rooted at the run
// workspace via os.Root, so escapes are rejected by the OS.
func FileTools(ws WorkspaceFunc) ([]tool.Tool, error) {
	read, err := functiontool.New(functiontool.Config{
		Name:        "read",
		Description: "Read a text file inside the workspace. Optional offset (1-based line) and limit (lines).",
	}, func(ctx agent.Context, args readArgs) (textResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return textResult{}, err
		}
		defer root.Close()
		rel, err := cleanRel(args.Path)
		if err != nil {
			return textResult{}, err
		}
		data, err := fs.ReadFile(root.FS(), rel)
		if err != nil {
			return textResult{}, err
		}
		lines := strings.Split(string(data), "\n")
		offset := args.Offset
		if offset <= 0 {
			offset = 1
		}
		limit := args.Limit
		if limit <= 0 {
			limit = 2000
		}
		start := offset - 1
		if start > len(lines) {
			start = len(lines)
		}
		end := start + limit
		if end > len(lines) {
			end = len(lines)
		}
		return textResult{Content: strings.Join(lines[start:end], "\n")}, nil
	})
	if err != nil {
		return nil, err
	}

	write, err := functiontool.New(functiontool.Config{
		Name:        "write",
		Description: "Write a text file inside the workspace, creating parent directories. Overwrites existing files.",
	}, func(ctx agent.Context, args writeArgs) (okResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return okResult{}, err
		}
		defer root.Close()
		rel, err := cleanRel(args.Path)
		if err != nil {
			return okResult{}, err
		}
		if dir := path.Dir(rel); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return okResult{}, err
			}
		}
		f, err := root.Create(rel)
		if err != nil {
			return okResult{}, err
		}
		defer f.Close()
		if _, err := f.WriteString(args.Content); err != nil {
			return okResult{}, err
		}
		return okResult{OK: true, Message: fmt.Sprintf("wrote %d bytes to %s", len(args.Content), rel)}, nil
	})
	if err != nil {
		return nil, err
	}

	edit, err := functiontool.New(functiontool.Config{
		Name:        "edit",
		Description: "Replace exact text in a workspace file. Replaces the first occurrence unless all=true.",
	}, func(ctx agent.Context, args editArgs) (okResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return okResult{}, err
		}
		defer root.Close()
		rel, err := cleanRel(args.Path)
		if err != nil {
			return okResult{}, err
		}
		data, err := fs.ReadFile(root.FS(), rel)
		if err != nil {
			return okResult{}, err
		}
		content := string(data)
		if !strings.Contains(content, args.OldText) {
			return okResult{}, fmt.Errorf("old_text not found in %s", rel)
		}
		var updated string
		if args.All {
			updated = strings.ReplaceAll(content, args.OldText, args.NewText)
		} else {
			updated = strings.Replace(content, args.OldText, args.NewText, 1)
		}
		f, err := root.Create(rel)
		if err != nil {
			return okResult{}, err
		}
		defer f.Close()
		if _, err := f.WriteString(updated); err != nil {
			return okResult{}, err
		}
		return okResult{OK: true, Message: "edited " + rel}, nil
	})
	if err != nil {
		return nil, err
	}

	grep, err := functiontool.New(functiontool.Config{
		Name:        "grep",
		Description: "Search workspace text files for a literal pattern. Returns file:line matches (capped).",
	}, func(ctx agent.Context, args grepArgs) (textResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return textResult{}, err
		}
		defer root.Close()
		base, err := cleanRel(args.Path)
		if err != nil {
			return textResult{}, err
		}
		var matches []string
		fsys := root.FS()
		err = fs.WalkDir(fsys, base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" && p != "." {
					return fs.SkipDir
				}
				return nil
			}
			data, err := fs.ReadFile(fsys, p)
			if err != nil || isBinary(data) {
				return nil
			}
			for i, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, args.Pattern) {
					matches = append(matches, fmt.Sprintf("%s:%d: %s", p, i+1, strings.TrimSpace(line)))
					if len(matches) >= 200 {
						return fs.SkipAll
					}
				}
			}
			return nil
		})
		if err != nil {
			return textResult{}, err
		}
		if len(matches) == 0 {
			return textResult{Content: "no matches"}, nil
		}
		return textResult{Content: strings.Join(matches, "\n")}, nil
	})
	if err != nil {
		return nil, err
	}

	find, err := functiontool.New(functiontool.Config{
		Name:        "find",
		Description: "Find workspace files whose name matches a glob or substring pattern.",
	}, func(ctx agent.Context, args findArgs) (textResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return textResult{}, err
		}
		defer root.Close()
		base, err := cleanRel(args.Path)
		if err != nil {
			return textResult{}, err
		}
		var found []string
		fsys := root.FS()
		err = fs.WalkDir(fsys, base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" && p != "." {
					return fs.SkipDir
				}
				return nil
			}
			ok, _ := path.Match(args.Pattern, d.Name())
			if ok || strings.Contains(d.Name(), args.Pattern) {
				found = append(found, p)
				if len(found) >= 500 {
					return fs.SkipAll
				}
			}
			return nil
		})
		if err != nil {
			return textResult{}, err
		}
		return textResult{Content: strings.Join(found, "\n")}, nil
	})
	if err != nil {
		return nil, err
	}

	tree, err := functiontool.New(functiontool.Config{
		Name:        "tree",
		Description: "List the workspace directory tree up to a depth (default 3).",
	}, func(ctx agent.Context, args treeArgs) (textResult, error) {
		root, _, err := openRoot(ctx, ws)
		if err != nil {
			return textResult{}, err
		}
		defer root.Close()
		base, err := cleanRel(args.Path)
		if err != nil {
			return textResult{}, err
		}
		depth := args.Depth
		if depth <= 0 {
			depth = 3
		}
		var lines []string
		fsys := root.FS()
		err = fs.WalkDir(fsys, base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			lvl := strings.Count(p, "/")
			if base != "." {
				lvl -= strings.Count(base, "/")
			}
			if lvl > depth {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			indent := strings.Repeat("  ", lvl)
			name := d.Name()
			if d.IsDir() {
				name += "/"
			}
			lines = append(lines, indent+name)
			if len(lines) >= 1000 {
				return fs.SkipAll
			}
			return nil
		})
		if err != nil {
			return textResult{}, err
		}
		return textResult{Content: strings.Join(lines, "\n")}, nil
	})
	if err != nil {
		return nil, err
	}

	return []tool.Tool{read, write, edit, grep, find, tree}, nil
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for _, b := range data[:n] {
		if b == 0 {
			return true
		}
	}
	return false
}
