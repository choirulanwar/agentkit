package agentkit

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// IsTransientError is the single shared transient-error classifier
// used by both retry layers (Bab 8.1): per-request retries inside a
// model call and the per-run retry that only fires before any output
// was produced. Rate limits, gateway/availability statuses, timeouts
// and connection failures are transient; everything else is not.
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := err.Error()
	for _, frag := range []string{
		"429", "500", "502", "503", "504",
		"rate limit", "rate_limit", "too many requests",
		"service unavailable", "bad gateway", "gateway timeout",
		"connection reset", "connection refused", "eof",
		"timeout", "temporarily unavailable", "overloaded",
	} {
		if strings.Contains(strings.ToLower(msg), frag) {
			return true
		}
	}
	return false
}

// retryBackoff is the delay before retry attempt n (0-based).
func retryBackoff(attempt int) time.Duration {
	d := 300 * time.Millisecond << attempt
	if d > 3*time.Second {
		d = 3 * time.Second
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
