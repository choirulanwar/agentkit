// Package codingpack is agentkit's coding pack (Bab 9.2): git
// tools, an LSP client, process-mode subagent support with git
// worktree isolation. It is inert unless the host enables the
// coding pack.
package codingpack

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ProcessResult is the outcome of one subprocess run.
type ProcessResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// RunProcess runs `sh -c <command>` in dir with the input on stdin,
// bounded by timeout and an output cap.
func RunProcess(ctx context.Context, dir, command, stdin string, timeout time.Duration) (ProcessResult, error) {
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf cappedWriter
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	res := ProcessResult{Stdout: outBuf.String(), Stderr: errBuf.String()}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if err != nil && res.ExitCode == 0 {
		res.ExitCode = -1
	}
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("process timed out after %s", timeout)
	}
	return res, nil
}

type cappedWriter struct {
	buf strings.Builder
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	const capBytes = 256 * 1024
	if w.buf.Len() < capBytes {
		room := capBytes - w.buf.Len()
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *cappedWriter) String() string { return w.buf.String() }

// WorktreeManager creates and removes isolated git worktrees for
// process-mode subagents (Bab 8.4).
type WorktreeManager struct {
	repoDir string
	base    string // directory holding worktrees; default <repo>/.agentkit-worktrees
}

// NewWorktreeManager creates a manager for the repo at repoDir.
func NewWorktreeManager(repoDir string) *WorktreeManager {
	return &WorktreeManager{repoDir: repoDir, base: filepath.Join(repoDir, ".agentkit-worktrees")}
}

// Create adds a detached worktree for name and returns its path
// plus a cleanup function that removes it.
func (m *WorktreeManager) Create(ctx context.Context, name string) (string, func(), error) {
	if err := os.MkdirAll(m.base, 0o755); err != nil {
		return "", nil, err
	}
	path := filepath.Join(m.base, sanitizeName(name))
	_ = os.RemoveAll(path)
	cmd := exec.CommandContext(ctx, "git", "worktree", "add", "--detach", path, "HEAD")
	cmd.Dir = m.repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("git worktree add: %w: %s", err, string(out))
	}
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rm := exec.CommandContext(cctx, "git", "worktree", "remove", "--force", path)
		rm.Dir = m.repoDir
		_ = rm.Run()
		_ = os.RemoveAll(path)
		// Drop the holding directory too when it is empty (fails
		// harmlessly while other worktrees are still active).
		_ = os.Remove(m.base)
	}
	return path, cleanup, nil
}

func sanitizeName(s string) string {
	r := strings.NewReplacer("/", "-", "\\", "-", " ", "-", "..", "-")
	return r.Replace(s)
}
