package agentkit

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Provider is one model provider account from config.json (Bab 3.1).
type Provider struct {
	Name      string `json:"name"`
	BaseURL   string `json:"baseUrl"`
	APIKeyEnv string `json:"apiKeyEnv"`
	// APIKey is a literal key; APIKeyEnv is preferred so secrets stay
	// in the host's environment.
	APIKey   string `json:"apiKey"`
	Protocol string `json:"protocol"` // "chat-completions" (default) | "responses" | "anthropic" | "gemini"
	// ContextWindow optionally declares the model's context window in
	// tokens; used by autocompact (Bab 5). Default 128000.
	ContextWindow int `json:"contextWindow"`
	// Models optionally declares the provider's explicit model list.
	// When non-empty, a per-run model override (X-Agentkit-Model)
	// naming a model outside this list fails the run; when empty,
	// any model name is accepted and the provider itself reports
	// unknown models.
	Models []string `json:"models,omitempty"`
}

// HasModel reports whether name is in the provider's declared
// model list. A provider with no declared list accepts every name.
func (p Provider) HasModel(name string) bool {
	if len(p.Models) == 0 {
		return true
	}
	for _, m := range p.Models {
		if m == name {
			return true
		}
	}
	return false
}

// APIKeyResolved returns the provider's API key, preferring the
// environment variable named by APIKeyEnv.
func (p Provider) APIKeyResolved() string {
	if p.APIKeyEnv != "" {
		if v := os.Getenv(p.APIKeyEnv); v != "" {
			return v
		}
	}
	return p.APIKey
}

// RoleRef binds a model role to a provider + model pair (Bab 3.1).
type RoleRef struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// BudgetConfig holds the hard token guardrails (Bab 8.7).
type BudgetConfig struct {
	MaxTokensPerRun     int `json:"maxTokensPerRun"`
	MaxTokensPerSession int `json:"maxTokensPerSession"`
}

// ApprovalConfig holds the per-action approval policy (Bab 8.7).
type ApprovalConfig struct {
	RequireForTools  []string `json:"requireForTools"`
	DenyBashPatterns []string `json:"denyBashPatterns"`
}

// RequiresApproval reports whether the named tool needs HITL approval.
func (a ApprovalConfig) RequiresApproval(toolName string) bool {
	for _, n := range a.RequireForTools {
		if n == toolName {
			return true
		}
	}
	return false
}

// HookDef is one shell hook from config.json (Bab 8.6).
type HookDef struct {
	Event   string `json:"event"`   // beforeTool | afterTool | beforeTurn | afterTurn
	Command string `json:"command"` // run via sh -c with a JSON payload on stdin
}

// FileConfig is the parsed config.json (Bab 3.1). Unknown fields are
// ignored for forward compatibility.
type FileConfig struct {
	Providers  []Provider         `json:"providers"`
	Roles      map[string]RoleRef `json:"roles"`
	Budget     BudgetConfig       `json:"budget"`
	Approval   ApprovalConfig     `json:"approval"`
	Hooks      []HookDef          `json:"hooks"`
	CodingPack bool               `json:"codingPack"`
	MemoryPack bool               `json:"memoryPack"`
}

// LoadFileConfig reads <root>/config.json. A missing file yields an
// empty config (hosts may configure everything through Config); a
// malformed file is an error.
func LoadFileConfig(root string) (*FileConfig, error) {
	fc := &FileConfig{Roles: map[string]RoleRef{}}
	data, err := os.ReadFile(filepath.Join(root, "config.json"))
	if os.IsNotExist(err) {
		return fc, nil
	}
	if err != nil {
		return nil, fmt.Errorf("agentkit: read config.json: %w", err)
	}
	if err := json.Unmarshal(data, fc); err != nil {
		return nil, fmt.Errorf("agentkit: parse config.json: %w", err)
	}
	if fc.Roles == nil {
		fc.Roles = map[string]RoleRef{}
	}
	return fc, nil
}

// ProviderByName returns the named provider.
func (fc *FileConfig) ProviderByName(name string) (Provider, bool) {
	for _, p := range fc.Providers {
		if p.Name == name {
			return p, true
		}
	}
	return Provider{}, false
}
