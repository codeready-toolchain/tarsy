package config

import (
	"fmt"
	"sync"

	"gopkg.in/yaml.v3"
)

// ChainConfig defines a multi-stage agent chain configuration
type ChainConfig struct {
	// Alert types this chain handles (required, min 1)
	AlertTypes []string `yaml:"alert_types" validate:"required,min=1"`

	// Human-readable description
	Description string `yaml:"description,omitempty"`

	// Stages to execute (required, min 1)
	Stages []StageConfig `yaml:"stages" validate:"required,min=1,dive"`

	// Optional chat configuration
	Chat *ChatConfig `yaml:"chat,omitempty"`

	// Optional scoring configuration
	Scoring *ScoringConfig `yaml:"scoring,omitempty"`

	// Optional agents run after automatic scoring (requires scoring enabled)
	PostInvestigation []PostInvestigationConfig `yaml:"post_investigation,omitempty"`

	// Chain-level LLM provider override
	LLMProvider string `yaml:"llm_provider,omitempty"`

	// Executive summary pairing (overrides defaults.executive_summary).
	// Deprecated aliases: executive_summary_provider / executive_summary_backend /
	// executive_summary_fallback_list.
	ExecutiveSummary *JobPairing `yaml:"executive_summary,omitempty"`

	// Compose (amended-report) pairing (overrides defaults.compose).
	// Deprecated aliases: compose_provider / compose_backend / compose_fallback_list.
	Compose *JobPairing `yaml:"compose,omitempty"`

	// Chain-level LLM backend override
	LLMBackend LLMBackend `yaml:"llm_backend,omitempty"`

	// Named catalog list for this chain. Expanded at resolve time. Empty /
	// omitted inherits the next less-specific layer.
	FallbackList string `yaml:"fallback_list,omitempty"`

	// Named label_maps catalog entry for this chain. Empty / omitted inherits
	// defaults.label_map. Explicit builtin wins over a custom defaults selector.
	LabelMap string `yaml:"label_map,omitempty"`

	// Named field_sets catalog entry for this chain. Empty / omitted inherits
	// defaults.field_set. The reserved value none turns extraction off.
	FieldSet string `yaml:"field_set,omitempty"`

	// Chain-level fallback providers override.
	// Deprecated: use fallback_lists + fallback_list. Still honored when
	// fallback_list is unset. Mixing both on this node is a load-time error.
	FallbackProviders []FallbackProviderEntry `yaml:"fallback_providers,omitempty"`

	// Chain-level max iterations override
	MaxIterations *int `yaml:"max_iterations,omitempty" validate:"omitempty,min=1"`

	// Chain-level MCP servers override
	MCPServers []string `yaml:"mcp_servers,omitempty"`

	// Sub-agents available to orchestrator agents in this chain
	SubAgents SubAgentRefs `yaml:"sub_agents,omitempty"`
}

// UnmarshalYAML accepts nested compose / executive_summary blocks and the
// deprecated compose_* / executive_summary_* keys (migrated into the blocks).
func (c *ChainConfig) UnmarshalYAML(value *yaml.Node) error {
	type raw ChainConfig
	aux := struct {
		*raw              `yaml:",inline"`
		deprecatedJobKeys `yaml:",inline"`
	}{raw: (*raw)(c)}
	if err := value.Decode(&aux); err != nil {
		return err
	}
	return applyDeprecatedJobPairings(&c.Compose, &c.ExecutiveSummary, aux.deprecatedJobKeys, value)
}

// StageConfig defines a single stage in a chain
type StageConfig struct {
	// Stage name (required)
	Name string `yaml:"name" validate:"required"`

	// Agents to execute (always use array, min 1)
	// Single agent: [{name: "AgentName"}]
	// Multiple agents: [{name: "Agent1"}, {name: "Agent2"}]
	Agents []StageAgentConfig `yaml:"agents" validate:"required,min=1,dive"`

	// Replicas for simple redundancy (default: 1)
	// Run same agent N times with same config
	Replicas int `yaml:"replicas,omitempty" validate:"omitempty,min=1"`

	// Success policy for parallel execution ("all" or "any")
	SuccessPolicy SuccessPolicy `yaml:"success_policy,omitempty"`

	// Stage-level max iterations override
	MaxIterations *int `yaml:"max_iterations,omitempty" validate:"omitempty,min=1"`

	// Stage-level MCP servers override
	MCPServers []string `yaml:"mcp_servers,omitempty"`

	// Named catalog list for this stage. Expanded at resolve time. Empty /
	// omitted inherits the next less-specific layer.
	FallbackList string `yaml:"fallback_list,omitempty"`

	// Stage-level fallback providers override.
	// Deprecated: use fallback_lists + fallback_list. Still honored when
	// fallback_list is unset. Mixing both on this node is a load-time error.
	FallbackProviders []FallbackProviderEntry `yaml:"fallback_providers,omitempty"`

	// Sub-agents available to orchestrator agents in this stage
	SubAgents SubAgentRefs `yaml:"sub_agents,omitempty"`

	// Optional synthesis configuration (for parallel execution)
	Synthesis *SynthesisConfig `yaml:"synthesis,omitempty"`
}

// ChainRegistry stores chain configurations in memory with thread-safe access
type ChainRegistry struct {
	chains map[string]*ChainConfig
	mu     sync.RWMutex
}

// NewChainRegistry creates a new chain registry
func NewChainRegistry(chains map[string]*ChainConfig) *ChainRegistry {
	// Defensive copy to prevent external mutation
	copied := make(map[string]*ChainConfig, len(chains))
	for k, v := range chains {
		copied[k] = v
	}
	return &ChainRegistry{
		chains: copied,
	}
}

// Get retrieves a chain configuration by ID (thread-safe)
func (r *ChainRegistry) Get(chainID string) (*ChainConfig, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	chain, exists := r.chains[chainID]
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrChainNotFound, chainID)
	}
	return chain, nil
}

// GetByAlertType retrieves the first chain that handles the given alert type (thread-safe)
func (r *ChainRegistry) GetByAlertType(alertType string) (*ChainConfig, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	chainID := r.findChainIDByAlertType(alertType)
	if chainID == "" {
		return nil, fmt.Errorf("%w for alert type: %s", ErrChainNotFound, alertType)
	}
	return r.chains[chainID], nil
}

// GetIDByAlertType retrieves the chain ID that handles the given alert type (thread-safe)
func (r *ChainRegistry) GetIDByAlertType(alertType string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	chainID := r.findChainIDByAlertType(alertType)
	if chainID == "" {
		return "", fmt.Errorf("%w for alert type: %s", ErrChainNotFound, alertType)
	}
	return chainID, nil
}

// findChainIDByAlertType is an unexported helper that assumes the lock is held
func (r *ChainRegistry) findChainIDByAlertType(alertType string) string {
	for chainID, chain := range r.chains {
		for _, at := range chain.AlertTypes {
			if at == alertType {
				return chainID
			}
		}
	}
	return ""
}

// GetAll returns all chain configurations (thread-safe, returns copy)
func (r *ChainRegistry) GetAll() map[string]*ChainConfig {
	r.mu.RLock()
	defer r.mu.RUnlock()

	// Return a copy to prevent external modification
	result := make(map[string]*ChainConfig, len(r.chains))
	for k, v := range r.chains {
		result[k] = v
	}
	return result
}

// Has checks if a chain exists in the registry (thread-safe)
func (r *ChainRegistry) Has(chainID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, exists := r.chains[chainID]
	return exists
}

// Len returns the number of chains in the registry (thread-safe)
func (r *ChainRegistry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.chains)
}
