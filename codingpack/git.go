package codingpack

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// WorkspaceFunc resolves the run workspace (mirrors kittools).
type WorkspaceFunc func(ctx context.Context) (string, error)

// CommitMessageFunc generates a commit message for a diff (the
// host wires it to the commit model role, Bab 9.2).
type CommitMessageFunc func(ctx context.Context, diff string) (string, error)

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

type emptyArgs struct{}
type diffArgs struct {
	Staged bool   `json:"staged,omitempty"`
	Path   string `json:"path,omitempty"`
}
type commitMsgArgs struct {
	Staged bool `json:"staged,omitempty"`
}
type textResult struct {
	Content string `json:"content"`
}

// Hunk is one parsed hunk of a unified diff.
type Hunk struct {
	File     string `json:"file"`
	Header   string `json:"header"`
	OldStart int    `json:"oldStart"`
	OldLines int    `json:"oldLines"`
	NewStart int    `json:"newStart"`
	NewLines int    `json:"newLines"`
	Body     string `json:"body"`
}

// ParseDiffHunks parses a unified diff into per-file hunks.
func ParseDiffHunks(diff string) []Hunk {
	var hunks []Hunk
	var curFile string
	var cur *Hunk
	flush := func() {
		if cur != nil {
			hunks = append(hunks, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+++ b/"):
			curFile = strings.TrimPrefix(line, "+++ b/")
		case strings.HasPrefix(line, "@@"):
			flush()
			h := Hunk{File: curFile, Header: line}
			var os_, ol, ns, nl int
			// @@ -a,b +c,d @@
			if _, err := fmt.Sscanf(line, "@@ -%d,%d +%d,%d @@", &os_, &ol, &ns, &nl); err == nil {
				h.OldStart, h.OldLines, h.NewStart, h.NewLines = os_, ol, ns, nl
			} else if _, err := fmt.Sscanf(line, "@@ -%d +%d @@", &os_, &ns); err == nil {
				h.OldStart, h.NewStart = os_, ns
			}
			cur = &h
		default:
			if cur != nil {
				cur.Body += line + "\n"
			}
		}
	}
	flush()
	return hunks
}

// GitTools returns the coding pack's git tools (Bab 9.2):
// git_overview, git_diff, git_hunks, git_commit_message.
func GitTools(ws WorkspaceFunc, commitMsg CommitMessageFunc) ([]tool.Tool, error) {
	overview, err := functiontool.New(functiontool.Config{
		Name:        "git_overview",
		Description: "Overview of the git repository in the workspace: branch, status summary, recent commits.",
	}, func(ctx agent.Context, args emptyArgs) (textResult, error) {
		dir, err := ws(ctx)
		if err != nil {
			return textResult{}, err
		}
		branch, err := git(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil {
			return textResult{}, err
		}
		status, _ := git(ctx, dir, "status", "--short")
		log, _ := git(ctx, dir, "log", "--oneline", "-10")
		content := fmt.Sprintf("repo: %s\nbranch: %s\nstatus:\n%s\nrecent commits:\n%s",
			filepath.Base(dir), strings.TrimSpace(branch), status, log)
		return textResult{Content: content}, nil
	})
	if err != nil {
		return nil, err
	}

	diff, err := functiontool.New(functiontool.Config{
		Name:        "git_diff",
		Description: "Unified diff of the workspace repository (optionally staged only, optionally one path).",
	}, func(ctx agent.Context, args diffArgs) (textResult, error) {
		dir, err := ws(ctx)
		if err != nil {
			return textResult{}, err
		}
		gitArgs := []string{"diff"}
		if args.Staged {
			gitArgs = append(gitArgs, "--cached")
		}
		if args.Path != "" {
			gitArgs = append(gitArgs, "--", args.Path)
		}
		out, err := git(ctx, dir, gitArgs...)
		if err != nil {
			return textResult{}, err
		}
		if strings.TrimSpace(out) == "" {
			out = "(no changes)"
		}
		return textResult{Content: out}, nil
	})
	if err != nil {
		return nil, err
	}

	hunks, err := functiontool.New(functiontool.Config{
		Name:        "git_hunks",
		Description: "The workspace diff parsed into structured hunks (file, header, ranges, body).",
	}, func(ctx agent.Context, args diffArgs) (map[string]any, error) {
		dir, err := ws(ctx)
		if err != nil {
			return nil, err
		}
		gitArgs := []string{"diff"}
		if args.Staged {
			gitArgs = append(gitArgs, "--cached")
		}
		if args.Path != "" {
			gitArgs = append(gitArgs, "--", args.Path)
		}
		out, err := git(ctx, dir, gitArgs...)
		if err != nil {
			return nil, err
		}
		hs := ParseDiffHunks(out)
		items := make([]any, len(hs))
		for i, h := range hs {
			items[i] = map[string]any{
				"file": h.File, "header": h.Header,
				"oldStart": h.OldStart, "oldLines": h.OldLines,
				"newStart": h.NewStart, "newLines": h.NewLines,
				"body": h.Body,
			}
		}
		return map[string]any{"hunks": items, "count": len(hs)}, nil
	})
	if err != nil {
		return nil, err
	}

	commitMessage, err := functiontool.New(functiontool.Config{
		Name:        "git_commit_message",
		Description: "Generate a conventional commit message for the current diff using the commit model role.",
	}, func(ctx agent.Context, args commitMsgArgs) (textResult, error) {
		if commitMsg == nil {
			return textResult{}, fmt.Errorf("no commit message generator configured")
		}
		dir, err := ws(ctx)
		if err != nil {
			return textResult{}, err
		}
		gitArgs := []string{"diff"}
		if args.Staged {
			gitArgs = append(gitArgs, "--cached")
		}
		out, err := git(ctx, dir, gitArgs...)
		if err != nil {
			return textResult{}, err
		}
		if strings.TrimSpace(out) == "" {
			return textResult{Content: "(no changes to describe)"}, nil
		}
		msg, err := commitMsg(ctx, out)
		if err != nil {
			return textResult{}, err
		}
		return textResult{Content: msg}, nil
	})
	if err != nil {
		return nil, err
	}

	return []tool.Tool{overview, diff, hunks, commitMessage}, nil
}
