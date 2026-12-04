package agentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/openaimodel"
)

// ResolvedModel is the outcome of resolving a role (Bab 6.4).
type ResolvedModel struct {
	LLM          model.LLM
	ProviderName string
	ModelName    string
	// ContextWindow is the model's declared context window in
	// tokens (0 = unknown, autocompact uses DefaultContextWindow).
	ContextWindow int
}

// DefaultContextWindow is assumed when a provider declares none.
const DefaultContextWindow = 128000

// resolveRole maps a role name to a concrete model. A role missing
// from config.json falls back to the "default" role, and the fall
// is logged (Bab 6.4). When no role resolves at all (no providers
// configured and no LLMFactory), the returned LLM is nil and the
// caller decides how to surface that.
func (k *Kit) resolveRole(ctx context.Context, role string) (*ResolvedModel, error) {
	return k.resolveRoleModel(ctx, role, "")
}

// resolveRoleModel is resolveRole with a per-run model override:
// when modelOverride is non-empty it replaces the role's configured
// model name while keeping the role's provider. A provider that
// declares an explicit model list rejects an override outside the
// list. Only the main agent's model resolution passes an override
// (see resolvingModel); role-based resolutions (subagents,
// compaction, commit messages) always pass "".
func (k *Kit) resolveRoleModel(ctx context.Context, role, modelOverride string) (*ResolvedModel, error) {
	if role == "" {
		role = "default"
	}
	ref, ok := k.fcfg.Roles[role]
	if !ok && role != "default" {
		k.logger.Warn("agentkit: role not in config.json, falling back to default", "role", role)
		ref, ok = k.fcfg.Roles["default"]
		role = "default"
	}
	if !ok {
		// No roles configured at all. With an LLMFactory the host
		// still gets a say (empty provider, role as model name);
		// without one there is simply no model.
		if k.cfg.LLMFactory != nil {
			modelName := role
			if modelOverride != "" {
				modelName = modelOverride
			}
			llm, err := k.cfg.LLMFactory(ctx, Provider{}, modelName)
			if err != nil {
				return nil, err
			}
			return &ResolvedModel{LLM: llm, ModelName: modelName}, nil
		}
		return &ResolvedModel{}, nil
	}
	provider, ok := k.fcfg.ProviderByName(ref.Provider)
	if !ok {
		return nil, fmt.Errorf("agentkit: role %q names unknown provider %q", role, ref.Provider)
	}
	modelName := ref.Model
	if modelOverride != "" {
		if !provider.HasModel(modelOverride) {
			return nil, fmt.Errorf("agentkit: model %q is not in provider %q's configured model list", modelOverride, provider.Name)
		}
		modelName = modelOverride
	}
	if k.cfg.LLMFactory != nil {
		llm, err := k.cfg.LLMFactory(ctx, provider, modelName)
		if err != nil {
			return nil, err
		}
		return &ResolvedModel{LLM: llm, ProviderName: provider.Name, ModelName: modelName, ContextWindow: provider.ContextWindow}, nil
	}
	llm, err := newProviderModel(ctx, provider, modelName)
	if err != nil {
		return nil, err
	}
	return &ResolvedModel{LLM: llm, ProviderName: provider.Name, ModelName: modelName, ContextWindow: provider.ContextWindow}, nil
}

// newProviderModel builds the ADK model for one provider. The
// built-in resolver speaks OpenAI Chat Completions by default and
// the Responses API on opt-in (Bab 6.4). Anthropic/Gemini protocols
// are recognized but not wired into the built-in resolver; hosts
// supply them through Config.LLMFactory.
func newProviderModel(ctx context.Context, p Provider, modelName string) (model.LLM, error) {
	switch strings.ToLower(p.Protocol) {
	case "", "chat-completions", "responses":
		api := openaimodel.APIChatCompletions
		if strings.EqualFold(p.Protocol, "responses") {
			api = openaimodel.APIResponses
		}
		base := strings.TrimRight(p.BaseURL, "/")
		if base != "" && !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return openaimodel.NewModel(ctx, modelName, &openaimodel.ClientConfig{
			APIKey:  p.APIKeyResolved(),
			BaseURL: base,
			API:     api,
			// OpenAI-compatible proxies (bansos-ext among them) sometimes
			// answer errors as {"error": "<string>"} instead of the
			// OpenAI object shape. openai-go parses the error body into
			// apierror.Error and fails with "json: cannot unmarshal string
			// into Go value of type apierror.Error" — which then becomes
			// the run's error and hides the provider's real message (seen
			// live 2026-12-04: a run died at its final step this way).
			// The transport below normalises that shape before the SDK
			// sees it, so the real message survives.
			HTTPClient: &http.Client{Transport: normalizeProviderErrorTransport(http.DefaultTransport)},
		})
	case "anthropic", "gemini":
		return nil, fmt.Errorf("agentkit: provider %q protocol %q is not wired into the built-in resolver; supply it via Config.LLMFactory", p.Name, p.Protocol)
	default:
		return nil, fmt.Errorf("agentkit: provider %q has unknown protocol %q", p.Name, p.Protocol)
	}
}

// ---------------------------------------------------------------------------
// Provider error-shape normalisation
// ---------------------------------------------------------------------------

// maxProviderErrorBody is the largest error body the transport will
// buffer for rewriting. Error payloads are small; anything bigger is
// passed through untouched rather than buffered.
const maxProviderErrorBody = 1 << 20

// normalizeProviderErrorTransport wraps a RoundTripper so that
// OpenAI-compatible providers returning a string-shaped error —
// {"error": "<message>"} — are rewritten into the object shape the
// OpenAI SDK expects, {"error": {"message": ..., "type": "api_error",
// "code": "<status>", "param": ""}}, before the SDK parses it.
// Without this, openai-go's requestconfig fails parsing the body
// ("json: cannot unmarshal string into Go value of type
// apierror.Error") and that parse failure masks the provider's real
// error message. Success responses and already-object errors pass
// through byte-for-byte.
func normalizeProviderErrorTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if err != nil || resp == nil || resp.StatusCode < 400 {
			return resp, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderErrorBody+1))
		_ = resp.Body.Close()
		if err != nil || len(body) == 0 || len(body) > maxProviderErrorBody {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		var envelope struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &envelope) != nil || len(envelope.Error) == 0 {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		var msg string
		if json.Unmarshal(envelope.Error, &msg) != nil {
			// Already an object (or another shape): untouched.
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		rewritten, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": msg,
				"type":    "api_error",
				"code":    strconv.Itoa(resp.StatusCode),
				"param":   "",
			},
		})
		if err != nil {
			resp.Body = io.NopCloser(bytes.NewReader(body))
			return resp, nil
		}
		resp.Body = io.NopCloser(bytes.NewReader(rewritten))
		resp.ContentLength = int64(len(rewritten))
		resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
		return resp, nil
	})
}

// roundTripFunc adapts a plain function into an http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
