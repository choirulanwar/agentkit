package agentkit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// hookRunner executes the shell hooks declared in config.json
// (Bab 8.6). Each hook runs via `sh -c` with a JSON payload on
// stdin, bounded at 10s. Failures are logged, not fatal — except a
// beforeTool hook exiting non-zero, which vetoes the tool call and
// its output becomes the denial shown to the model.
type hookRunner struct {
	defs   []HookDef
	logger *slog.Logger
}

func newHookRunner(defs []HookDef, logger *slog.Logger) *hookRunner {
	return &hookRunner{defs: defs, logger: logger}
}

func (h *hookRunner) has(event string) bool {
	for _, d := range h.defs {
		if d.Event == event {
			return true
		}
	}
	return false
}

// run executes every hook for event with the payload. For
// beforeTool it returns (true, message) when a hook vetoes.
func (h *hookRunner) run(ctx context.Context, event string, payload map[string]any) (bool, string) {
	for _, d := range h.defs {
		if d.Event != event {
			continue
		}
		data, _ := json.Marshal(payload)
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(cctx, "sh", "-c", d.Command)
		cmd.Stdin = strings.NewReader(string(data))
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			h.logger.Warn("agentkit: shell hook failed", "event", event, "command", d.Command, "err", err, "output", string(out))
			if event == "beforeTool" {
				return true, fmt.Sprintf("blocked by beforeTool hook: %s", strings.TrimSpace(string(out)))
			}
			continue
		}
		h.logger.Debug("agentkit: shell hook ran", "event", event, "command", d.Command)
	}
	return false, ""
}
