package api

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/cost"
)

// --- Response DTOs (allowlist; snake_case JSON) ---

// SystemConfigResponse is returned by GET /api/v1/system/config.
type SystemConfigResponse struct {
	Defaults      *DefaultsView                         `json:"defaults"`
	Queue         *QueueView                            `json:"queue"`
	System        SystemView                            `json:"system"`
	FallbackLists map[string][]CatalogFallbackEntryView `json:"fallback_lists"`
	LabelMaps     map[string]LabelMapView               `json:"label_maps"`
	FieldSets     map[string]FieldSetView               `json:"field_sets"`
	Agents        map[string]AgentView                  `json:"agents"`
	Chains        map[string]ChainView                  `json:"chains"`
	MCPServers    map[string]MCPServerView              `json:"mcp_servers"`
	LLMProviders  map[string]LLMProviderView            `json:"llm_providers"`
	Skills        map[string]SkillMetaView              `json:"skills"`
}

// SystemConfigSkillResponse is returned by GET /api/v1/system/config/skills/:name.
type SystemConfigSkillResponse struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Body        string `json:"body"`
}

// SanitizedTransport is the fail-closed MCP transport allowlist.
type SanitizedTransport struct {
	Type              string   `json:"type"`
	Command           string   `json:"command,omitempty"`
	Args              []string `json:"args,omitempty"`
	URL               string   `json:"url,omitempty"`
	VerifySSL         *bool    `json:"verify_ssl,omitempty"`
	Timeout           int      `json:"timeout,omitempty"`
	EnvKeys           []string `json:"env_keys,omitempty"`
	CustomHeaderKeys  []string `json:"custom_header_keys,omitempty"`
	SessionCleanupURL string   `json:"session_cleanup_url,omitempty"`
	BearerTokenSet    bool     `json:"bearer_token_set"`
}

// MCPServerView is a sanitized MCP server config entry.
type MCPServerView struct {
	Transport     SanitizedTransport    `json:"transport"`
	Instructions  string                `json:"instructions,omitempty"`
	DataMasking   *config.MaskingConfig `json:"data_masking,omitempty"`
	Summarization *MCPSummarizationView `json:"summarization,omitempty"`
}

// AgentView is the agent config view (no llm_provider or fallback_list).
type AgentView struct {
	Type               string            `json:"type,omitempty"`
	Description        string            `json:"description,omitempty"`
	MCPServers         []string          `json:"mcp_servers,omitempty"`
	CustomInstructions string            `json:"custom_instructions"`
	LLMBackend         string            `json:"llm_backend,omitempty"`
	MaxIterations      *int              `json:"max_iterations,omitempty"`
	NativeTools        map[string]bool   `json:"native_tools,omitempty"`
	Orchestrator       *OrchestratorView `json:"orchestrator"`
	Skills             *[]string         `json:"skills"`
	RequiredSkills     []string          `json:"required_skills,omitempty"`
}

// OrchestratorView emits duration fields as strings.
type OrchestratorView struct {
	MaxConcurrentAgents *int    `json:"max_concurrent_agents,omitempty"`
	AgentTimeout        *string `json:"agent_timeout,omitempty"`
}

// ChainView is the chain config view.
type ChainView struct {
	AlertTypes        []string                `json:"alert_types"`
	Description       string                  `json:"description,omitempty"`
	Stages            []StageView             `json:"stages"`
	Chat              *ChatView               `json:"chat,omitempty"`
	Scoring           *ScoringView            `json:"scoring,omitempty"`
	PostInvestigation []PostInvestigationView `json:"post_investigation,omitempty"`
	LLMProvider       string                  `json:"llm_provider,omitempty"`
	ExecutiveSummary  *JobPairingView         `json:"executive_summary,omitempty"`
	Compose           *JobPairingView         `json:"compose,omitempty"`
	LLMBackend        string                  `json:"llm_backend,omitempty"`
	FallbackList      string                  `json:"fallback_list,omitempty"`
	LabelMap          string                  `json:"label_map,omitempty"`
	FieldSet          string                  `json:"field_set,omitempty"`
	FallbackProviders []FallbackProviderView  `json:"fallback_providers,omitempty"`
	MaxIterations     *int                    `json:"max_iterations,omitempty"`
	MCPServers        []string                `json:"mcp_servers,omitempty"`
	SubAgents         []SubAgentView          `json:"sub_agents,omitempty"`
}

// StageView is a chain stage.
type StageView struct {
	Name              string                 `json:"name"`
	Agents            []StageAgentView       `json:"agents"`
	Replicas          int                    `json:"replicas,omitempty"`
	SuccessPolicy     string                 `json:"success_policy,omitempty"`
	MaxIterations     *int                   `json:"max_iterations,omitempty"`
	MCPServers        []string               `json:"mcp_servers,omitempty"`
	FallbackList      string                 `json:"fallback_list,omitempty"`
	FallbackProviders []FallbackProviderView `json:"fallback_providers,omitempty"`
	SubAgents         []SubAgentView         `json:"sub_agents,omitempty"`
	Synthesis         *SynthesisView         `json:"synthesis,omitempty"`
}

// StageAgentView is a stage agent reference with overrides.
type StageAgentView struct {
	Name              string                 `json:"name"`
	Type              string                 `json:"type,omitempty"`
	LLMProvider       string                 `json:"llm_provider,omitempty"`
	LLMBackend        string                 `json:"llm_backend,omitempty"`
	MaxIterations     *int                   `json:"max_iterations,omitempty"`
	MCPServers        []string               `json:"mcp_servers,omitempty"`
	SubAgents         []SubAgentView         `json:"sub_agents,omitempty"`
	FallbackList      string                 `json:"fallback_list,omitempty"`
	FallbackProviders []FallbackProviderView `json:"fallback_providers,omitempty"`
	RequiredSkills    []string               `json:"required_skills,omitempty"`
	Skills            []string               `json:"skills,omitempty"`
}

// SubAgentView is a sub-agent reference.
type SubAgentView struct {
	Name           string   `json:"name"`
	LLMProvider    string   `json:"llm_provider,omitempty"`
	LLMBackend     string   `json:"llm_backend,omitempty"`
	MaxIterations  *int     `json:"max_iterations,omitempty"`
	MCPServers     []string `json:"mcp_servers,omitempty"`
	FallbackList   string   `json:"fallback_list,omitempty"`
	RequiredSkills []string `json:"required_skills,omitempty"`
	Skills         []string `json:"skills,omitempty"`
}

// CatalogFallbackEntryView is one fallback_lists catalog entry (matches catalog YAML).
type CatalogFallbackEntryView struct {
	LLMProvider string `json:"llm_provider"`
	LLMBackend  string `json:"llm_backend"`
}

// LabelMapView is one label_maps catalog entry (matches catalog YAML).
type LabelMapView struct {
	Multi        bool            `json:"multi"`
	Instructions string          `json:"instructions"`
	Labels       []LabelSpecView `json:"labels"`
}

// LabelSpecView is one label in a LabelMapView.
type LabelSpecView struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// FieldSetView is one field_sets catalog entry (matches catalog YAML).
type FieldSetView struct {
	Instructions string          `json:"instructions,omitempty"`
	Fields       []FieldSpecView `json:"fields"`
}

// FieldSpecView is one field in a FieldSetView. MaxValues is the effective
// limit (the default when YAML omits it).
type FieldSpecView struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Pattern        string   `json:"pattern,omitempty"`
	MaxValues      int      `json:"max_values"`
	RequiredLabels []string `json:"required_labels,omitempty"`
}

// FallbackProviderView is a deprecated fallback_providers entry (matches inline YAML).
type FallbackProviderView struct {
	Provider string `json:"provider"`
	Backend  string `json:"backend"`
}

// SynthesisView is stage synthesis config.
type SynthesisView struct {
	Agent        string `json:"agent,omitempty"`
	LLMBackend   string `json:"llm_backend,omitempty"`
	LLMProvider  string `json:"llm_provider,omitempty"`
	FallbackList string `json:"fallback_list,omitempty"`
}

// ChatView is chain chat config.
type ChatView struct {
	Enabled       bool           `json:"enabled"`
	Agent         string         `json:"agent,omitempty"`
	LLMBackend    string         `json:"llm_backend,omitempty"`
	LLMProvider   string         `json:"llm_provider,omitempty"`
	MCPServers    []string       `json:"mcp_servers,omitempty"`
	MaxIterations *int           `json:"max_iterations,omitempty"`
	SubAgents     []SubAgentView `json:"sub_agents,omitempty"`
	FallbackList  string         `json:"fallback_list,omitempty"`
}

// ScoringView is scoring config.
type ScoringView struct {
	Enabled       bool     `json:"enabled"`
	Agent         string   `json:"agent,omitempty"`
	LLMBackend    string   `json:"llm_backend,omitempty"`
	LLMProvider   string   `json:"llm_provider,omitempty"`
	MCPServers    []string `json:"mcp_servers,omitempty"`
	MaxIterations *int     `json:"max_iterations,omitempty"`
	FallbackList  string   `json:"fallback_list,omitempty"`
}

// PostInvestigationView is one chain post_investigation entry.
type PostInvestigationView struct {
	Name                 string         `json:"name"`
	Agent                string         `json:"agent"`
	MinScore             *int           `json:"min_score,omitempty"`
	LabelsAny            []string       `json:"labels_any,omitempty"`
	LabelsNone           []string       `json:"labels_none,omitempty"`
	IncludeInvestigation bool           `json:"include_investigation"`
	Timeout              string         `json:"timeout,omitempty"`
	LLMProvider          string         `json:"llm_provider,omitempty"`
	LLMBackend           string         `json:"llm_backend,omitempty"`
	FallbackList         string         `json:"fallback_list,omitempty"`
	MaxIterations        *int           `json:"max_iterations,omitempty"`
	MCPServers           []string       `json:"mcp_servers,omitempty"`
	SubAgents            []SubAgentView `json:"sub_agents,omitempty"`
}

// SummarizationView is defaults.summarization (named provider/backend/list).
type SummarizationView struct {
	LLMProvider  string `json:"llm_provider,omitempty"`
	LLMBackend   string `json:"llm_backend,omitempty"`
	FallbackList string `json:"fallback_list,omitempty"`
}

// MCPSummarizationView is an MCP server summarization block, including
// server-only enablement and size fields.
type MCPSummarizationView struct {
	Enabled              *bool  `json:"enabled,omitempty"`
	SizeThresholdTokens  int    `json:"size_threshold_tokens,omitempty"`
	SummaryMaxTokenLimit int    `json:"summary_max_token_limit,omitempty"`
	LLMProvider          string `json:"llm_provider,omitempty"`
	LLMBackend           string `json:"llm_backend,omitempty"`
}

// LLMProviderView is an LLM provider config entry.
type LLMProviderView struct {
	Type            string          `json:"type"`
	Model           string          `json:"model"`
	APIKeyEnv       string          `json:"api_key_env,omitempty"`
	CredentialsEnv  string          `json:"credentials_env,omitempty"`
	ProjectEnv      string          `json:"project_env,omitempty"`
	LocationEnv     string          `json:"location_env,omitempty"`
	BaseURL         string          `json:"base_url,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	NativeTools     map[string]bool `json:"native_tools,omitempty"`
}

// SkillMetaView is skill metadata (no body).
type SkillMetaView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// NamedAgentPairingView is defaults.agents.<name> (pair + list only).
type NamedAgentPairingView struct {
	LLMProvider  string `json:"llm_provider,omitempty"`
	LLMBackend   string `json:"llm_backend,omitempty"`
	FallbackList string `json:"fallback_list,omitempty"`
}

// JobPairingView is compose / executive_summary pairing.
type JobPairingView = NamedAgentPairingView

// DefaultsView is system-wide defaults.
type DefaultsView struct {
	LLMProvider       string                           `json:"llm_provider,omitempty"`
	Compose           *JobPairingView                  `json:"compose,omitempty"`
	ExecutiveSummary  *JobPairingView                  `json:"executive_summary,omitempty"`
	MaxIterations     *int                             `json:"max_iterations,omitempty"`
	LLMBackend        string                           `json:"llm_backend,omitempty"`
	FallbackList      string                           `json:"fallback_list,omitempty"`
	LabelMap          string                           `json:"label_map,omitempty"`
	FieldSet          string                           `json:"field_set,omitempty"`
	FallbackProviders []FallbackProviderView           `json:"fallback_providers,omitempty"`
	Scoring           *ScoringView                     `json:"scoring,omitempty"`
	Summarization     *SummarizationView               `json:"summarization,omitempty"`
	SuccessPolicy     string                           `json:"success_policy,omitempty"`
	AlertType         string                           `json:"alert_type,omitempty"`
	Runbook           string                           `json:"runbook,omitempty"`
	AlertMasking      *AlertMaskingView                `json:"alert_masking,omitempty"`
	Orchestrator      *OrchestratorView                `json:"orchestrator,omitempty"`
	Memory            *MemoryView                      `json:"memory,omitempty"`
	Agents            map[string]NamedAgentPairingView `json:"agents,omitempty"`
}

// AlertMaskingView is alert masking defaults.
type AlertMaskingView struct {
	Enabled      bool   `json:"enabled"`
	PatternGroup string `json:"pattern_group"`
}

// MemoryView is investigation memory config.
type MemoryView struct {
	Enabled              bool          `json:"enabled"`
	MaxInject            int           `json:"max_inject,omitempty"`
	ReflectorMemoryLimit int           `json:"reflector_memory_limit,omitempty"`
	Embedding            EmbeddingView `json:"embedding,omitempty"`
}

// EmbeddingView is embedding model config (api_key_env name only).
type EmbeddingView struct {
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
	Dimensions int    `json:"dimensions,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
}

// QueueView emits all queue durations as strings.
type QueueView struct {
	WorkerCount             int    `json:"worker_count"`
	MaxConcurrentSessions   int    `json:"max_concurrent_sessions"`
	PollInterval            string `json:"poll_interval"`
	PollIntervalJitter      string `json:"poll_interval_jitter"`
	SessionTimeout          string `json:"session_timeout"`
	GracefulShutdownTimeout string `json:"graceful_shutdown_timeout"`
	ScoringShutdownTimeout  string `json:"scoring_shutdown_timeout"`
	// PostInvestigationShutdownTimeout is the post-investigation drain window during shutdown.
	PostInvestigationShutdownTimeout string `json:"post_investigation_shutdown_timeout"`
	OrphanDetectionInterval          string `json:"orphan_detection_interval"`
	OrphanThreshold                  string `json:"orphan_threshold"`
	HeartbeatInterval                string `json:"heartbeat_interval"`
}

// SystemView is GitHub/Slack/runbooks/retention/dashboard settings.
type SystemView struct {
	GitHub           *GitHubView         `json:"github,omitempty"`
	Slack            *SlackView          `json:"slack,omitempty"`
	Runbooks         *RunbooksView       `json:"runbooks,omitempty"`
	Retention        *RetentionView      `json:"retention,omitempty"`
	CostEstimation   *CostEstimationView `json:"cost_estimation,omitempty"`
	PromptCaching    *PromptCachingView  `json:"prompt_caching,omitempty"`
	DashboardURL     string              `json:"dashboard_url,omitempty"`
	AllowedWSOrigins []string            `json:"allowed_ws_origins"`
}

// CostEstimationView is cost-estimation settings + catalog status for Config Viewer.
type CostEstimationView struct {
	Enabled    bool                     `json:"enabled"`
	ModelRates map[string]ModelRateView `json:"model_rates,omitempty"`
	Promotions []PromotionView          `json:"promotions,omitempty"`
	Catalog    CostCatalogStatusView    `json:"catalog"`
}

// PromptCachingView is the cluster prompt-caching kill switch for Config Viewer.
type PromptCachingView struct {
	Enabled bool `json:"enabled"`
}

// ModelRateView is a flat per-million USD override.
type ModelRateView struct {
	InputPerMillion  float64 `json:"input_per_million"`
	OutputPerMillion float64 `json:"output_per_million"`
}

// PromotionView is a time-bounded rate with lifecycle for Config Viewer.
type PromotionView struct {
	ID               string  `json:"id,omitempty"`
	Model            string  `json:"model"`
	InputPerMillion  float64 `json:"input_per_million"`
	OutputPerMillion float64 `json:"output_per_million"`
	Start            *string `json:"start,omitempty"`  // RFC3339 UTC; omitted when already-active
	End              string  `json:"end"`              // RFC3339 UTC
	Status           string  `json:"status,omitempty"` // active | upcoming | expired
}

// CostCatalogStatusView describes the in-memory price catalog.
type CostCatalogStatusView struct {
	Source     string  `json:"source"`
	EntryCount int     `json:"entry_count"`
	LastFetch  *string `json:"last_fetch,omitempty"` // RFC3339
	LastError  string  `json:"last_error,omitempty"`
}

// GitHubView shows token env name only.
type GitHubView struct {
	TokenEnv string `json:"token_env,omitempty"`
}

// SlackView shows token env name only.
type SlackView struct {
	Enabled  bool   `json:"enabled"`
	TokenEnv string `json:"token_env,omitempty"`
	Channel  string `json:"channel,omitempty"`
}

// RunbooksView is runbook system config.
type RunbooksView struct {
	RepoURL        string   `json:"repo_url,omitempty"`
	CacheTTL       string   `json:"cache_ttl,omitempty"`
	AllowedDomains []string `json:"allowed_domains,omitempty"`
}

// RetentionView emits durations as strings.
type RetentionView struct {
	SessionRetentionDays int    `json:"session_retention_days"`
	EventTTL             string `json:"event_ttl"`
	CleanupInterval      string `json:"cleanup_interval"`
}

// --- Builder ---

func buildSystemConfigResponse(cfg *config.Config, costBook *cost.Book) SystemConfigResponse {
	resp := SystemConfigResponse{
		FallbackLists: map[string][]CatalogFallbackEntryView{},
		LabelMaps:     map[string]LabelMapView{},
		FieldSets:     map[string]FieldSetView{},
		Agents:        map[string]AgentView{},
		Chains:        map[string]ChainView{},
		MCPServers:    map[string]MCPServerView{},
		LLMProviders:  map[string]LLMProviderView{},
		Skills:        map[string]SkillMetaView{},
		System: SystemView{
			AllowedWSOrigins: []string{},
		},
	}
	if cfg == nil {
		return resp
	}

	resp.FallbackLists = buildFallbackLists(cfg.FallbackLists)
	resp.LabelMaps = buildLabelMaps(cfg.LabelMaps)
	resp.FieldSets = buildFieldSets(cfg.FieldSets)
	resp.Defaults = buildDefaultsView(cfg.Defaults)
	resp.Queue = buildQueueView(cfg.Queue)
	resp.System = buildSystemView(cfg, costBook)

	if cfg.AgentRegistry != nil {
		agents := cfg.AgentRegistry.GetAll()
		resp.Agents = make(map[string]AgentView, len(agents))
		for _, name := range sortedKeys(agents) {
			resp.Agents[name] = buildAgentView(agents[name])
		}
	}

	if cfg.ChainRegistry != nil {
		chains := cfg.ChainRegistry.GetAll()
		resp.Chains = make(map[string]ChainView, len(chains))
		for _, id := range sortedKeys(chains) {
			resp.Chains[id] = buildChainView(chains[id])
		}
	}

	if cfg.MCPServerRegistry != nil {
		servers := cfg.MCPServerRegistry.GetAll()
		resp.MCPServers = make(map[string]MCPServerView, len(servers))
		for _, id := range sortedKeys(servers) {
			resp.MCPServers[id] = buildMCPServerView(servers[id])
		}
	}

	if cfg.LLMProviderRegistry != nil {
		providers := cfg.LLMProviderRegistry.GetAll()
		resp.LLMProviders = make(map[string]LLMProviderView, len(providers))
		for _, id := range sortedKeys(providers) {
			resp.LLMProviders[id] = buildLLMProviderView(providers[id])
		}
	}

	if cfg.SkillRegistry != nil {
		skills := cfg.SkillRegistry.GetAll()
		resp.Skills = make(map[string]SkillMetaView, len(skills))
		for _, name := range sortedKeys(skills) {
			s := skills[name]
			resp.Skills[name] = SkillMetaView{
				Name:        s.Name,
				Description: s.Description,
			}
		}
	}

	return resp
}

func buildDefaultsView(d *config.Defaults) *DefaultsView {
	if d == nil {
		return nil
	}
	view := &DefaultsView{
		LLMProvider:       d.LLMProvider,
		Compose:           buildJobPairingView(d.Compose),
		ExecutiveSummary:  buildJobPairingView(d.ExecutiveSummary),
		MaxIterations:     d.MaxIterations,
		LLMBackend:        string(d.LLMBackend),
		FallbackList:      d.FallbackList,
		LabelMap:          d.LabelMap,
		FieldSet:          d.FieldSet,
		FallbackProviders: buildFallbackProviders(d.FallbackProviders),
		Scoring:           buildScoringView(d.Scoring),
		Summarization:     buildSummarizationView(d.Summarization),
		SuccessPolicy:     string(d.SuccessPolicy),
		AlertType:         d.AlertType,
		Runbook:           d.Runbook,
		Orchestrator:      buildOrchestratorView(d.Orchestrator),
		Agents:            buildNamedAgentPairingViews(d.Agents),
	}
	if d.AlertMasking != nil {
		view.AlertMasking = &AlertMaskingView{
			Enabled:      d.AlertMasking.Enabled,
			PatternGroup: d.AlertMasking.PatternGroup,
		}
	}
	if d.Memory != nil {
		view.Memory = &MemoryView{
			Enabled:              d.Memory.Enabled,
			MaxInject:            d.Memory.MaxInject,
			ReflectorMemoryLimit: d.Memory.ReflectorMemoryLimit,
			Embedding: EmbeddingView{
				Provider:   string(d.Memory.Embedding.Provider),
				Model:      d.Memory.Embedding.Model,
				APIKeyEnv:  d.Memory.Embedding.APIKeyEnv,
				Dimensions: d.Memory.Embedding.Dimensions,
				BaseURL:    d.Memory.Embedding.BaseURL,
			},
		}
	}
	return view
}

func buildQueueView(q *config.QueueConfig) *QueueView {
	if q == nil {
		return nil
	}
	return &QueueView{
		WorkerCount:                      q.WorkerCount,
		MaxConcurrentSessions:            q.MaxConcurrentSessions,
		PollInterval:                     durationString(q.PollInterval),
		PollIntervalJitter:               durationString(q.PollIntervalJitter),
		SessionTimeout:                   durationString(q.SessionTimeout),
		GracefulShutdownTimeout:          durationString(q.GracefulShutdownTimeout),
		ScoringShutdownTimeout:           durationString(q.ScoringShutdownTimeout),
		PostInvestigationShutdownTimeout: durationString(q.PostInvestigationShutdownTimeout),
		OrphanDetectionInterval:          durationString(q.OrphanDetectionInterval),
		OrphanThreshold:                  durationString(q.OrphanThreshold),
		HeartbeatInterval:                durationString(q.HeartbeatInterval),
	}
}

func buildSystemView(cfg *config.Config, costBook *cost.Book) SystemView {
	view := SystemView{
		DashboardURL:     cfg.DashboardURL,
		AllowedWSOrigins: cfg.AllowedWSOrigins,
	}
	if view.AllowedWSOrigins == nil {
		view.AllowedWSOrigins = []string{}
	}
	if cfg.GitHub != nil {
		view.GitHub = &GitHubView{TokenEnv: cfg.GitHub.TokenEnv}
	}
	if cfg.Slack != nil {
		view.Slack = &SlackView{
			Enabled:  cfg.Slack.Enabled,
			TokenEnv: cfg.Slack.TokenEnv,
			Channel:  cfg.Slack.Channel,
		}
	}
	if cfg.Runbooks != nil {
		view.Runbooks = &RunbooksView{
			RepoURL:        cfg.Runbooks.RepoURL,
			CacheTTL:       durationString(cfg.Runbooks.CacheTTL),
			AllowedDomains: cfg.Runbooks.AllowedDomains,
		}
	}
	if cfg.Retention != nil {
		view.Retention = &RetentionView{
			SessionRetentionDays: cfg.Retention.SessionRetentionDays,
			EventTTL:             durationString(cfg.Retention.EventTTL),
			CleanupInterval:      durationString(cfg.Retention.CleanupInterval),
		}
	}
	view.CostEstimation = buildCostEstimationView(cfg.CostEstimation, costBook)
	view.PromptCaching = buildPromptCachingView(cfg.PromptCaching)
	return view
}

func buildPromptCachingView(cfg *config.PromptCachingConfig) *PromptCachingView {
	enabled := true
	if cfg != nil {
		enabled = cfg.Enabled
	}
	return &PromptCachingView{Enabled: enabled}
}

func buildCostEstimationView(cfg *config.CostEstimationConfig, book *cost.Book) *CostEstimationView {
	if book != nil {
		st := book.Status()
		rates := make(map[string]ModelRateView, len(st.ModelRates))
		for k, v := range st.ModelRates {
			rates[k] = ModelRateView{
				InputPerMillion:  v.InputPerMillion,
				OutputPerMillion: v.OutputPerMillion,
			}
		}
		promos := make([]PromotionView, len(st.Promotions))
		for i, p := range st.Promotions {
			promos[i] = promotionStatusToView(p)
		}
		cat := CostCatalogStatusView{
			Source:     st.Catalog.Source,
			EntryCount: st.Catalog.EntryCount,
			LastError:  st.Catalog.LastError,
		}
		if st.Catalog.LastFetch != nil {
			s := st.Catalog.LastFetch.UTC().Format(time.RFC3339)
			cat.LastFetch = &s
		}
		return &CostEstimationView{
			Enabled:    st.Enabled,
			ModelRates: rates,
			Promotions: promos,
			Catalog:    cat,
		}
	}

	// Config-only fallback (book not wired yet).
	enabled := true
	rates := map[string]ModelRateView{}
	var promos []PromotionView
	if cfg != nil {
		enabled = cfg.Enabled
		for k, v := range cfg.ModelRates {
			rates[k] = ModelRateView{
				InputPerMillion:  v.InputPerMillion,
				OutputPerMillion: v.OutputPerMillion,
			}
		}
		promos = make([]PromotionView, 0, len(cfg.Promotions))
		now := time.Now().UTC()
		for _, p := range cfg.Promotions {
			promos = append(promos, promotionConfigToView(p, now))
		}
	}
	return &CostEstimationView{
		Enabled:    enabled,
		ModelRates: rates,
		Promotions: promos,
		Catalog: CostCatalogStatusView{
			Source: "none",
		},
	}
}

func promotionStatusToView(p cost.PromotionStatus) PromotionView {
	v := PromotionView{
		ID:               p.ID,
		Model:            p.Model,
		InputPerMillion:  p.InputPerMillion,
		OutputPerMillion: p.OutputPerMillion,
		End:              p.End.UTC().Format(time.RFC3339),
		Status:           string(p.Status),
	}
	if p.Start != nil {
		s := p.Start.UTC().Format(time.RFC3339)
		v.Start = &s
	}
	return v
}

func promotionConfigToView(p config.PromotionConfig, now time.Time) PromotionView {
	v := PromotionView{
		ID:               p.ID,
		Model:            p.Model,
		InputPerMillion:  p.InputPerMillion,
		OutputPerMillion: p.OutputPerMillion,
		End:              p.End, // may be raw YAML; prefer parsed when possible
	}
	start, end, err := config.ParsePromotionWindow(p.Start, p.End)
	if err != nil {
		return v
	}
	v.End = end.UTC().Format(time.RFC3339)
	if start != nil {
		s := start.UTC().Format(time.RFC3339)
		v.Start = &s
	}
	// Derive lifecycle when times parse.
	switch {
	case (start == nil || !now.Before(*start)) && now.Before(end):
		v.Status = string(cost.PromotionActive)
	case start != nil && now.Before(*start):
		v.Status = string(cost.PromotionUpcoming)
	default:
		v.Status = string(cost.PromotionExpired)
	}
	return v
}

func buildAgentView(a *config.AgentConfig) AgentView {
	if a == nil {
		return AgentView{}
	}
	return AgentView{
		Type:               string(a.Type),
		Description:        a.Description,
		MCPServers:         a.MCPServers,
		CustomInstructions: a.CustomInstructions,
		LLMBackend:         string(a.LLMBackend),
		MaxIterations:      a.MaxIterations,
		NativeTools:        nativeToolsToMap(a.NativeTools),
		Orchestrator:       buildOrchestratorView(a.Orchestrator),
		Skills:             a.Skills,
		RequiredSkills:     a.RequiredSkills,
	}
}

func buildOrchestratorView(o *config.OrchestratorConfig) *OrchestratorView {
	if o == nil {
		return nil
	}
	view := &OrchestratorView{
		MaxConcurrentAgents: o.MaxConcurrentAgents,
	}
	if o.AgentTimeout != nil {
		s := durationString(*o.AgentTimeout)
		view.AgentTimeout = &s
	}
	return view
}

func buildChainView(c *config.ChainConfig) ChainView {
	if c == nil {
		return ChainView{}
	}
	stages := make([]StageView, 0, len(c.Stages))
	for _, st := range c.Stages {
		stages = append(stages, buildStageView(st))
	}
	return ChainView{
		AlertTypes:        c.AlertTypes,
		Description:       c.Description,
		Stages:            stages,
		Chat:              buildChatView(c.Chat),
		Scoring:           buildScoringView(c.Scoring),
		PostInvestigation: buildPostInvestigationViews(c.PostInvestigation),
		LLMProvider:       c.LLMProvider,
		ExecutiveSummary:  buildJobPairingView(c.ExecutiveSummary),
		Compose:           buildJobPairingView(c.Compose),
		LLMBackend:        string(c.LLMBackend),
		FallbackList:      c.FallbackList,
		LabelMap:          c.LabelMap,
		FieldSet:          c.FieldSet,
		FallbackProviders: buildFallbackProviders(c.FallbackProviders),
		MaxIterations:     c.MaxIterations,
		MCPServers:        c.MCPServers,
		SubAgents:         buildSubAgentViews(c.SubAgents),
	}
}

func buildStageView(st config.StageConfig) StageView {
	agents := make([]StageAgentView, 0, len(st.Agents))
	for _, a := range st.Agents {
		agents = append(agents, StageAgentView{
			Name:              a.Name,
			Type:              string(a.Type),
			LLMProvider:       a.LLMProvider,
			LLMBackend:        string(a.LLMBackend),
			MaxIterations:     a.MaxIterations,
			MCPServers:        a.MCPServers,
			SubAgents:         buildSubAgentViews(a.SubAgents),
			FallbackList:      a.FallbackList,
			FallbackProviders: buildFallbackProviders(a.FallbackProviders),
			RequiredSkills:    a.RequiredSkills,
			Skills:            a.Skills,
		})
	}
	var synthesis *SynthesisView
	if st.Synthesis != nil {
		synthesis = &SynthesisView{
			Agent:        st.Synthesis.Agent,
			LLMBackend:   string(st.Synthesis.LLMBackend),
			LLMProvider:  st.Synthesis.LLMProvider,
			FallbackList: st.Synthesis.FallbackList,
		}
	}
	return StageView{
		Name:              st.Name,
		Agents:            agents,
		Replicas:          st.Replicas,
		SuccessPolicy:     string(st.SuccessPolicy),
		MaxIterations:     st.MaxIterations,
		MCPServers:        st.MCPServers,
		FallbackList:      st.FallbackList,
		FallbackProviders: buildFallbackProviders(st.FallbackProviders),
		SubAgents:         buildSubAgentViews(st.SubAgents),
		Synthesis:         synthesis,
	}
}

func buildChatView(c *config.ChatConfig) *ChatView {
	if c == nil {
		return nil
	}
	return &ChatView{
		Enabled:       c.IsEnabled(),
		Agent:         c.Agent,
		LLMBackend:    string(c.LLMBackend),
		LLMProvider:   c.LLMProvider,
		MCPServers:    c.MCPServers,
		MaxIterations: c.MaxIterations,
		SubAgents:     buildSubAgentViews(c.SubAgents),
		FallbackList:  c.FallbackList,
	}
}

func buildScoringView(s *config.ScoringConfig) *ScoringView {
	if s == nil {
		return nil
	}
	return &ScoringView{
		Enabled:       s.Enabled,
		Agent:         s.Agent,
		LLMBackend:    string(s.LLMBackend),
		LLMProvider:   s.LLMProvider,
		MCPServers:    s.MCPServers,
		MaxIterations: s.MaxIterations,
		FallbackList:  s.FallbackList,
	}
}

func buildPostInvestigationViews(entries []config.PostInvestigationConfig) []PostInvestigationView {
	if len(entries) == 0 {
		return nil
	}
	views := make([]PostInvestigationView, 0, len(entries))
	for _, e := range entries {
		var timeout string
		if e.Timeout > 0 {
			timeout = durationString(e.Timeout)
		}
		views = append(views, PostInvestigationView{
			Name:                 e.Name,
			Agent:                e.Agent,
			MinScore:             e.MinScore,
			LabelsAny:            e.LabelsAny,
			LabelsNone:           e.LabelsNone,
			IncludeInvestigation: e.IncludeInvestigation,
			Timeout:              timeout,
			LLMProvider:          e.LLMProvider,
			LLMBackend:           string(e.LLMBackend),
			FallbackList:         e.FallbackList,
			MaxIterations:        e.MaxIterations,
			MCPServers:           e.MCPServers,
			SubAgents:            buildSubAgentViews(e.SubAgents),
		})
	}
	return views
}

func buildSummarizationView(s *config.SummarizationConfig) *SummarizationView {
	if s == nil {
		return nil
	}
	return &SummarizationView{
		LLMProvider:  s.LLMProvider,
		LLMBackend:   string(s.LLMBackend),
		FallbackList: s.FallbackList,
	}
}

func buildJobPairingView(p *config.JobPairing) *JobPairingView {
	if p == nil {
		return nil
	}
	if p.LLMProvider == "" && p.LLMBackend == "" && p.FallbackList == "" {
		return nil
	}
	return &JobPairingView{
		LLMProvider:  p.LLMProvider,
		LLMBackend:   string(p.LLMBackend),
		FallbackList: p.FallbackList,
	}
}

func buildMCPSummarizationView(s *config.SummarizationConfig) *MCPSummarizationView {
	if s == nil {
		return nil
	}
	return &MCPSummarizationView{
		Enabled:              s.Enabled,
		SizeThresholdTokens:  s.SizeThresholdTokens,
		SummaryMaxTokenLimit: s.SummaryMaxTokenLimit,
		LLMProvider:          s.LLMProvider,
		LLMBackend:           string(s.LLMBackend),
	}
}

func buildSubAgentViews(refs config.SubAgentRefs) []SubAgentView {
	if refs == nil {
		return nil
	}
	out := make([]SubAgentView, 0, len(refs))
	for _, r := range refs {
		out = append(out, SubAgentView{
			Name:           r.Name,
			LLMProvider:    r.LLMProvider,
			LLMBackend:     string(r.LLMBackend),
			MaxIterations:  r.MaxIterations,
			MCPServers:     r.MCPServers,
			FallbackList:   r.FallbackList,
			RequiredSkills: r.RequiredSkills,
			Skills:         r.Skills,
		})
	}
	return out
}

func buildFallbackLists(lists map[string][]config.FallbackProviderEntry) map[string][]CatalogFallbackEntryView {
	out := make(map[string][]CatalogFallbackEntryView, len(lists))
	if lists == nil {
		return out
	}
	for _, name := range sortedKeys(lists) {
		out[name] = buildCatalogFallbackEntries(lists[name])
		if out[name] == nil {
			out[name] = []CatalogFallbackEntryView{}
		}
	}
	return out
}

func buildLabelMaps(catalog map[string]config.LabelMap) map[string]LabelMapView {
	out := make(map[string]LabelMapView, len(catalog))
	if catalog == nil {
		return out
	}
	for _, name := range sortedKeys(catalog) {
		out[name] = buildLabelMapView(catalog[name])
	}
	return out
}

func buildLabelMapView(m config.LabelMap) LabelMapView {
	labels := make([]LabelSpecView, 0, len(m.Labels))
	for _, spec := range m.Labels {
		labels = append(labels, LabelSpecView{
			Label:       spec.Label,
			Description: spec.Description,
		})
	}
	return LabelMapView{
		Multi:        m.Multi,
		Instructions: m.Instructions,
		Labels:       labels,
	}
}

func buildFieldSets(catalog map[string]config.FieldSet) map[string]FieldSetView {
	out := make(map[string]FieldSetView, len(catalog))
	for _, name := range sortedKeys(catalog) {
		s := catalog[name]
		fields := make([]FieldSpecView, 0, len(s.Fields))
		for _, f := range s.Fields {
			fields = append(fields, FieldSpecView{
				Name:           f.Name,
				Description:    f.Description,
				Pattern:        f.Pattern,
				MaxValues:      f.EffectiveMaxValues(),
				RequiredLabels: slices.Clone(f.RequiredLabels),
			})
		}
		out[name] = FieldSetView{Instructions: s.Instructions, Fields: fields}
	}
	return out
}

func buildNamedAgentPairingViews(agents map[string]config.NamedAgentPairing) map[string]NamedAgentPairingView {
	if len(agents) == 0 {
		return nil
	}
	out := make(map[string]NamedAgentPairingView, len(agents))
	for _, name := range sortedKeys(agents) {
		p := agents[name]
		out[name] = NamedAgentPairingView{
			LLMProvider:  p.LLMProvider,
			LLMBackend:   string(p.LLMBackend),
			FallbackList: p.FallbackList,
		}
	}
	return out
}

func buildCatalogFallbackEntries(entries []config.FallbackProviderEntry) []CatalogFallbackEntryView {
	if entries == nil {
		return nil
	}
	out := make([]CatalogFallbackEntryView, 0, len(entries))
	for _, e := range entries {
		out = append(out, CatalogFallbackEntryView{
			LLMProvider: e.Provider,
			LLMBackend:  string(e.ResolvedBackend()),
		})
	}
	return out
}

func buildFallbackProviders(entries []config.FallbackProviderEntry) []FallbackProviderView {
	if entries == nil {
		return nil
	}
	out := make([]FallbackProviderView, 0, len(entries))
	for _, e := range entries {
		out = append(out, FallbackProviderView{
			Provider: e.Provider,
			Backend:  string(e.ResolvedBackend()),
		})
	}
	return out
}

func buildMCPServerView(s *config.MCPServerConfig) MCPServerView {
	if s == nil {
		return MCPServerView{}
	}
	return MCPServerView{
		Transport:     sanitizeTransport(s.Transport),
		Instructions:  s.Instructions,
		DataMasking:   s.DataMasking,
		Summarization: buildMCPSummarizationView(s.Summarization),
	}
}

func buildLLMProviderView(p *config.LLMProviderConfig) LLMProviderView {
	if p == nil {
		return LLMProviderView{}
	}
	return LLMProviderView{
		Type:            string(p.Type),
		Model:           p.Model,
		APIKeyEnv:       p.APIKeyEnv,
		CredentialsEnv:  p.CredentialsEnv,
		ProjectEnv:      p.ProjectEnv,
		LocationEnv:     p.LocationEnv,
		BaseURL:         sanitizeURL(p.BaseURL),
		ReasoningEffort: config.EffectiveReasoningEffort(p.Model, p.ReasoningEffort),
		NativeTools:     nativeToolsToMap(p.NativeTools),
	}
}

// sanitizeTransport builds the fail-closed transport allowlist DTO.
func sanitizeTransport(t config.TransportConfig) SanitizedTransport {
	out := SanitizedTransport{
		Type:           string(t.Type),
		VerifySSL:      t.VerifySSL,
		Timeout:        t.Timeout,
		BearerTokenSet: t.BearerToken != "",
	}

	if t.Command != "" {
		if looksSecretBearing(t.Command) {
			out.Command = "***"
		} else {
			out.Command = t.Command
		}
	}

	if len(t.Args) > 0 {
		out.Args = []string{"***"}
	}
	if t.URL != "" {
		out.URL = sanitizeURL(t.URL)
	}

	if len(t.Env) > 0 {
		keys := slices.Collect(maps.Keys(t.Env))
		slices.Sort(keys)
		out.EnvKeys = keys
	}

	if len(t.CustomHeaders) > 0 {
		keys := slices.Collect(maps.Keys(t.CustomHeaders))
		slices.Sort(keys)
		out.CustomHeaderKeys = keys
	}

	if t.SessionCleanupURL != "" {
		// sanitizeURL percent-encodes path braces; restore {{ }} so session
		// templates remain readable in the config viewer.
		cleaned := sanitizeURL(t.SessionCleanupURL)
		cleaned = strings.ReplaceAll(cleaned, "%7B%7B", "{{")
		cleaned = strings.ReplaceAll(cleaned, "%7D%7D", "}}")
		out.SessionCleanupURL = cleaned
	}

	return out
}

// sanitizeURL returns a safe URL representation: scheme, host, port, and path
// are preserved; userinfo, query, and fragment (common secret carriers after
// ExpandEnv) are stripped. Unparseable secret-looking values become "***".
func sanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		if looksSecretBearing(raw) {
			return "***"
		}
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

var (
	// credentialPrefixes matches known secret prefixes (case-sensitive where typical).
	credentialPrefixes = []string{
		"ghp_", "gho_", "github_pat_", "xoxb-", "xoxp-", "sk-", "AKIA", "Bearer ",
	}
	// jwtLike matches JWT-shaped strings (header.payload.signature).
	jwtLike = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)
	// longTokenLike matches ≥32 contiguous token-like characters.
	// Path separators (/) are excluded so ordinary binary paths are not redacted.
	longTokenLike = regexp.MustCompile(`[A-Za-z0-9_+=\-]{32,}`)
)

// looksSecretBearing reports whether s looks like it embeds a live secret.
// Intentionally narrow; false positives redact to "***" which is acceptable.
func looksSecretBearing(s string) bool {
	if s == "" {
		return false
	}
	for _, prefix := range credentialPrefixes {
		if hasCredentialPrefix(s, prefix) {
			return true
		}
	}
	if jwtLike.MatchString(s) {
		return true
	}
	// Long high-entropy substrings atypical for a binary path.
	if longTokenLike.MatchString(s) {
		return true
	}
	return false
}

// hasCredentialPrefix reports whether prefix appears at a token boundary
// (start of string or after a non-alphanumeric character), so values like
// "risk-management-tool" do not match "sk-".
func hasCredentialPrefix(s, prefix string) bool {
	for idx := 0; idx <= len(s)-len(prefix); {
		i := strings.Index(s[idx:], prefix)
		if i < 0 {
			return false
		}
		abs := idx + i
		if abs == 0 || !isASCIIAlphaNum(s[abs-1]) {
			return true
		}
		idx = abs + 1
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// durationString emits durations without trailing zero-valued units
// (e.g. "40m", "5s") while preserving meaningful compound units ("1h30m").
func durationString(d time.Duration) string {
	if d == 0 {
		return "0s"
	}
	s := d.String()
	for {
		next := trimTrailingZeroUnit(s, "s")
		next = trimTrailingZeroUnit(next, "m")
		next = trimTrailingZeroUnit(next, "h")
		if next == s {
			return s
		}
		s = next
	}
}

// trimTrailingZeroUnit removes a trailing "0{unit}" only when the 0 is a full
// unit value (preceded by a non-digit), so "40m0s" → "40m" but "40m" stays.
func trimTrailingZeroUnit(s, unit string) string {
	suffix := "0" + unit
	if !strings.HasSuffix(s, suffix) || len(s) == len(suffix) {
		return s
	}
	before := s[len(s)-len(suffix)-1]
	if before >= '0' && before <= '9' {
		return s
	}
	return s[:len(s)-len(suffix)]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}

func nativeToolsToMap(tools map[config.GoogleNativeTool]bool) map[string]bool {
	if tools == nil {
		return nil
	}
	out := make(map[string]bool, len(tools))
	for k, v := range tools {
		out[string(k)] = v
	}
	return out
}
