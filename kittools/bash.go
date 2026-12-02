package kittools

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

// Bash output caps (pre-compactor): the supervisor itself keeps at
// most MaxBashCapturedBytes per stream so a runaway process cannot
// exhaust memory.
const (
	MaxBashCapturedBytes = 256 * 1024
	DefaultBashTimeout   = 120 * time.Second
	MaxBashTimeout       = 600 * time.Second
)

// Supervisor manages bash processes for runs (Bab 6.5): every
// process is registered, runs in its own process group, and can be
// killed cleanly when its run ends.
type Supervisor struct {
	mu    sync.Mutex
	procs map[*exec.Cmd]struct{}
	// Sink, when set, receives output lines as they are produced
	// (streaming). It must be fast and non-blocking.
	Sink func(stream, line string)
}

// NewSupervisor creates an empty supervisor.
func NewSupervisor() *Supervisor {
	return &Supervisor{procs: map[*exec.Cmd]struct{}{}}
}

// BashResult is the outcome of one supervised command.
type BashResult struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exitCode"`
	TimedOut  bool   `json:"timedOut,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

// Run executes `bash -c <command>` in dir with a timeout, streaming
// lines to the sink and capping captured output.
func (s *Supervisor) Run(ctx context.Context, dir, command string, timeout time.Duration) (BashResult, error) {
	if timeout <= 0 {
		timeout = DefaultBashTimeout
	}
	if timeout > MaxBashTimeout {
		timeout = MaxBashTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "bash", "-c", command)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return BashResult{}, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return BashResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return BashResult{}, err
	}
	s.mu.Lock()
	s.procs[cmd] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.procs, cmd)
		s.mu.Unlock()
	}()

	var wg sync.WaitGroup
	outBuf := &cappedBuffer{cap: MaxBashCapturedBytes}
	errBuf := &cappedBuffer{cap: MaxBashCapturedBytes}
	wg.Add(2)
	go func() { defer wg.Done(); s.pump(stdout, outBuf, "stdout") }()
	go func() { defer wg.Done(); s.pump(stderr, errBuf, "stderr") }()

	waitErr := cmd.Wait()
	wg.Wait()

	res := BashResult{
		Stdout:    outBuf.String(),
		Stderr:    errBuf.String(),
		Truncated: outBuf.truncated || errBuf.truncated,
	}
	if runCtx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
	} else if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if waitErr != nil && res.ExitCode == 0 {
		res.ExitCode = -1
	}
	return res, nil
}

func (s *Supervisor) pump(r io.Reader, buf *cappedBuffer, stream string) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		buf.WriteString(line + "\n")
		if s.Sink != nil {
			s.Sink(stream, line)
		}
	}
}

// Running reports how many processes are currently registered.
func (s *Supervisor) Running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.procs)
}

// KillAll kills every registered process group (run end / Kit
// close). Processes that already exited are ignored.
func (s *Supervisor) KillAll() {
	s.mu.Lock()
	procs := make([]*exec.Cmd, 0, len(s.procs))
	for c := range s.procs {
		procs = append(procs, c)
	}
	s.mu.Unlock()
	for _, c := range procs {
		if c.Process != nil {
			_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		}
	}
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       strings.Builder
	cap       int
	truncated bool
}

func (b *cappedBuffer) WriteString(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() >= b.cap {
		b.truncated = true
		return
	}
	if b.buf.Len()+len(s) > b.cap {
		s = s[:b.cap-b.buf.Len()]
		b.truncated = true
	}
	b.buf.WriteString(s)
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type bashArgs struct {
	Command        string `json:"command"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

// BashTool builds the bash function tool bound to one supervisor
// and a workspace resolver.
func BashTool(sup *Supervisor, ws WorkspaceFunc) (tool.Tool, error) {
	return BashToolDynamic(func(ctx context.Context) *Supervisor { return sup }, ws)
}

// BashToolDynamic is BashTool with the supervisor resolved per
// invocation (agentkit binds it to the live run's supervisor).
func BashToolDynamic(supFor func(ctx context.Context) *Supervisor, ws WorkspaceFunc) (tool.Tool, error) {
	return functiontool.New(functiontool.Config{
		Name:        "bash",
		Description: "Run a bash command inside the workspace with a managed supervisor (timeout + output caps, killed at run end).",
	}, func(ctx agent.Context, args bashArgs) (BashResult, error) {
		dir, err := ws(ctx)
		if err != nil {
			return BashResult{}, err
		}
		sup := supFor(ctx)
		if sup == nil {
			return BashResult{}, fmt.Errorf("no bash supervisor for this run")
		}
		to := time.Duration(args.TimeoutSeconds) * time.Second
		res, err := sup.Run(ctx, dir, args.Command, to)
		if err != nil {
			return BashResult{}, err
		}
		if res.TimedOut {
			res.Stderr += fmt.Sprintf("\n[agentkit: command timed out after %s]", to)
		}
		return res, nil
	})
}
