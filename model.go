package agentkit

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"google.golang.org/adk/v2/model"
)

// ErrBudgetExceeded is returned (wrapped) when a hard token budget
// of Bab 8.7 stops a run. Check with errors.Is.
var ErrBudgetExceeded = errors.New("agentkit: token budget exceeded")

// resolvingModel is the model.LLM every assembled agent carries: it
// resolves its role to a concrete provider model on every call
// (Bab 6.4), applies the per-request retry layer (Bab 8.1), feeds
// run metering (Bab 8.8) and enforces the hard budgets (Bab 8.7).
type resolvingModel struct {
	kit  *Kit
	role string
}

func (m *resolvingModel) Name() string { return "agentkit-role/" + m.role }

// runStateFor finds the live runState for the invocation a call
// belongs to, via its session triple.
func (k *Kit) runStateFor(ctx context.Context) *runState {
	appName, scopeHash, threadID, _, ok := sessionTriple(ctx)
	if !ok {
		return nil
	}
	return k.runs.get(appName, scopeHash, threadID)
}

func (m *resolvingModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		resolved, err := m.kit.resolveRole(ctx, m.role)
		if err != nil {
			yield(nil, err)
			return
		}
		if resolved.LLM == nil {
			yield(nil, fmt.Errorf("agentkit: no model configured for role %q (set providers+roles in config.json or Config.LLMFactory)", m.role))
			return
		}
		inner := resolved.LLM
		innerReq := *req
		if resolved.ModelName != "" {
			innerReq.Model = resolved.ModelName
		}
		rs := m.kit.runStateFor(ctx)
		if rs != nil {
			rs.mu.Lock()
			rs.providerName = resolved.ProviderName
			rs.modelName = resolved.ModelName
			rs.mu.Unlock()
		}

		const maxAttempts = 3
		for attempt := 0; attempt < maxAttempts; attempt++ {
			produced := false
			var callErr error
			for resp, err := range inner.GenerateContent(ctx, &innerReq, stream) {
				if err != nil {
					callErr = err
					break
				}
				produced = true
				if rs != nil && resp.UsageMetadata != nil && !resp.Partial {
					rs.addUsage(m.role, int64(resp.UsageMetadata.TotalTokenCount))
					if berr := m.kit.checkBudget(rs); berr != nil {
						yield(nil, berr)
						return
					}
				}
				if !yield(resp, nil) {
					return
				}
			}
			if callErr == nil {
				return
			}
			// Per-request retry layer: only before any output, only
			// for transient failures (Bab 8.1).
			if produced || !IsTransientError(callErr) || attempt == maxAttempts-1 {
				yield(nil, callErr)
				return
			}
			m.kit.logger.Warn("agentkit: transient model error, retrying", "role", m.role, "attempt", attempt+1, "err", callErr)
			if err := sleepCtx(ctx, retryBackoff(attempt)); err != nil {
				yield(nil, err)
				return
			}
		}
	}
}

// timeoutModel wraps a model.LLM so every call is cancelled at a
// fixed deadline (Bab 8.4 timeoutSeconds for in-process subagents).
// The deadline is set when the subagent tool is invoked, so a slow
// child is stopped even though ADK's agent.Context cannot be
// re-derived with a deadline by callers.
type timeoutModel struct {
	inner    model.LLM
	deadline time.Time
}

func (m *timeoutModel) Name() string { return m.inner.Name() }

func (m *timeoutModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		remaining := time.Until(m.deadline)
		if remaining <= 0 {
			yield(nil, context.DeadlineExceeded)
			return
		}
		ctx, cancel := context.WithTimeout(ctx, remaining)
		defer cancel()
		for resp, err := range m.inner.GenerateContent(ctx, req, stream) {
			if !yield(resp, err) {
				return
			}
		}
	}
}

// checkBudget enforces the hard guardrails of Bab 8.7 against a
// run's live metering.
func (k *Kit) checkBudget(rs *runState) error {
	b := k.fcfg.Budget
	_, total, _ := rs.totals()
	if b.MaxTokensPerRun > 0 && total > int64(b.MaxTokensPerRun) {
		return fmt.Errorf("%w: per-run limit %d exceeded (%d used)", ErrBudgetExceeded, b.MaxTokensPerRun, total)
	}
	if b.MaxTokensPerSession > 0 && rs.sessionBase+total > int64(b.MaxTokensPerSession) {
		return fmt.Errorf("%w: per-session limit %d exceeded (%d used)", ErrBudgetExceeded, b.MaxTokensPerSession, rs.sessionBase+total)
	}
	return nil
}
