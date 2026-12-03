package agentkit

import (
	"context"
	"fmt"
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
		})
	case "anthropic", "gemini":
		return nil, fmt.Errorf("agentkit: provider %q protocol %q is not wired into the built-in resolver; supply it via Config.LLMFactory", p.Name, p.Protocol)
	default:
		return nil, fmt.Errorf("agentkit: provider %q has unknown protocol %q", p.Name, p.Protocol)
	}
}
