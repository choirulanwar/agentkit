package agentkit

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// ErrBudgetExceeded is returned (wrapped) when a hard token budget
// of Bab 8.7 stops a run. Check with errors.Is.
var ErrBudgetExceeded = errors.New("agentkit: token budget exceeded")

// modelOverrideContextKey carries a per-run model override from
// the transport (X-Agentkit-Model header, Bab 7.5) down to the main
// agent's model resolution. The value lives only in the run's
// context, so it can never leak into another run.
type modelOverrideContextKey struct{}

// withModelOverride returns a context carrying a per-run model
// override (empty = no override).
func withModelOverride(ctx context.Context, model string) context.Context {
	if model == "" {
		return ctx
	}
	return context.WithValue(ctx, modelOverrideContextKey{}, model)
}

// modelOverrideFromContext extracts the per-run model override
// stored by withModelOverride ("" when absent).
func modelOverrideFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(modelOverrideContextKey{}).(string); ok {
		return v
	}
	return ""
}

// reasoningOverrideContextKey carries a per-run reasoning level
// from the transport (X-Agentkit-Reasoning header, Bab 7.5) down
// to the main agent's model call, alongside the model override.
type reasoningOverrideContextKey struct{}

// withReasoningOverride returns a context carrying a per-run
// reasoning level (empty = no override).
func withReasoningOverride(ctx context.Context, level string) context.Context {
	if level == "" {
		return ctx
	}
	return context.WithValue(ctx, reasoningOverrideContextKey{}, level)
}

// reasoningOverrideFromContext extracts the per-run reasoning
// level stored by withReasoningOverride ("" when absent).
func reasoningOverrideFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(reasoningOverrideContextKey{}).(string); ok {
		return v
	}
	return ""
}

// ReasoningLevels are the per-run reasoning levels the transport
// accepts (Bab 7.5). They map onto the OpenAI reasoning_effort the
// ADK OpenAI model derives from genai's ThinkingConfig: off sends
// effort "none" (a zero thinking budget), the rest send their own
// name. An absent override sends no reasoning parameter at all and
// the provider's default applies.
var ReasoningLevels = []string{"off", "minimal", "low", "medium", "high"}

// thinkingConfigForLevel maps one ReasoningLevels entry onto the
// genai ThinkingConfig the ADK model layer translates into a
// reasoning_effort parameter. Unknown levels are an error.
func thinkingConfigForLevel(level string) (*genai.ThinkingConfig, error) {
	switch level {
	case "off":
		zero := int32(0)
		return &genai.ThinkingConfig{ThinkingBudget: &zero}, nil
	case "minimal":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}, nil
	case "low":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow}, nil
	case "medium":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMedium}, nil
	case "high":
		return &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh}, nil
	default:
		return nil, fmt.Errorf("agentkit: unknown reasoning level %q (want one of %s)", level, strings.Join(ReasoningLevels, "|"))
	}
}

// resolvingModel is the model.LLM every assembled agent carries: it
// resolves its role to a concrete provider model on every call
// (Bab 6.4), applies the per-request retry layer (Bab 8.1), feeds
// run metering (Bab 8.8) and enforces the hard budgets (Bab 8.7).
type resolvingModel struct {
	kit  *Kit
	role string
	// fixedModel pins a concrete model name on the role's provider
	// (AgentDef.Model, v0.2). A per-run context override wins over
	// it; empty = the role's configured model.
	fixedModel string
	// main marks the root agent's model: only it honors a per-run
	// model override from the context. Subagent models are built
	// with main=false and always resolve from config.
	main bool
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
		override := m.fixedModel
		if m.main {
			if ctxOverride := modelOverrideFromContext(ctx); ctxOverride != "" {
				override = ctxOverride
			}
		}
		resolved, err := m.kit.resolveRoleModel(ctx, m.role, override)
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
		// Per-run reasoning override (Bab 7.5, main agent only):
		// stamp the level onto a copy of the request config; the
		// ADK OpenAI model turns it into reasoning_effort on the
		// wire. No override = config untouched = nothing sent.
		if m.main {
			if level := reasoningOverrideFromContext(ctx); level != "" {
				tc, terr := thinkingConfigForLevel(level)
				if terr != nil {
					yield(nil, terr)
					return
				}
				cfg := genai.GenerateContentConfig{}
				if innerReq.Config != nil {
					cfg = *innerReq.Config
				}
				cfg.ThinkingConfig = tc
				innerReq.Config = &cfg
			}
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
