// Command eval runs the agentkit Dev Pack eval harness (Bab 9.4):
// seven end-to-end scenarios against a scripted stub model. It
// prints a PASS/FAIL/SKIP table and exits non-zero when any
// scenario fails.
//
// Usage (from the module root):
//
//	go run ./cmd/eval
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/choirulanwar/agentkit/eval"
)

func main() {
	env := &eval.Env{}
	// Build the tiny MCP fixture server so the MCP scenario can
	// run; when the build is impossible (e.g. no Go toolchain on
	// PATH) the scenario reports SKIP instead of failing.
	if bin, err := buildEchoMCP(); err == nil {
		env.EchoMCPBinary = bin
		defer os.RemoveAll(filepath.Dir(bin))
	} else {
		fmt.Fprintf(os.Stderr, "note: echomcp fixture not built (%v); MCP scenario may SKIP\n", err)
	}

	results := eval.RunAll(context.Background(), env)
	failed := 0
	for _, r := range results {
		fmt.Printf("%-4s  %-24s %s\n", r.Status, r.Name, r.Detail)
		if r.Status == "FAIL" {
			failed++
		}
	}
	if failed > 0 {
		fmt.Printf("\n%d scenario(s) FAILED\n", failed)
		os.Exit(1)
	}
	fmt.Printf("\nall scenarios passed (skips allowed)\n")
}

func buildEchoMCP() (string, error) {
	dir, err := os.MkdirTemp("", "agentkit-eval-bin")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "echomcp")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/choirulanwar/agentkit/testdata/echomcp")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%v: %s", err, out)
	}
	return bin, nil
}
