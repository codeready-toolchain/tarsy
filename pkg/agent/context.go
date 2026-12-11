package agent

import (
	"context"
	"time"

	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/events"
	"github.com/codeready-toolchain/tarsy/pkg/models"
	"github.com/codeready-toolchain/tarsy/pkg/services"
)

// ExecutionContext carries all dependencies and state needed by an agent
// during execution. Created by the session executor for each agent run.
type ExecutionContext struct {
	// Identity
	SessionID   string
	StageID     string
	ExecutionID string
	AgentName   string
	AgentIndex  int

	// Alert data (pulled from AlertSession by executor).
	// Arbitrary text — not parsed, not assumed to be JSON.
	AlertData string

	// Alert type (from session/chain config)
	AlertType string

	// Stage type (investigation, action, synthesis, etc.)
	StageType string

	// Runbook content (fetched by executor, passed as text)
	RunbookContent string

	// Configuration (resolved from hierarchy)
	Config *ResolvedAgentConfig

	// Dependencies (injected by executor)
	LLMClient      LLMClient
	ToolExecutor   ToolExecutor
	EventPublisher EventPublisher // Real-time event delivery to WebSocket clients
	Services       *ServiceBundle

	// Prompt builder (injected by executor, stateless, shared across executions).
	// Implemented by prompt.PromptBuilder; interface avoids agent↔prompt import cycle.
	PromptBuilder PromptBuilder

	// Compose inputs (set by the executor for compose stages; empty otherwise).
	ComposeUpstreamReport string
	ComposeActionMemo     string

	// LabelMap is the resolved session label catalog entry for exec summary.
	// Zero value for other agent types.
	LabelMap config.LabelMap

	// FieldSet is the resolved session field set for exec summary. Nil when
	// the chain has no active field set (no extraction call). Nil for other
	// agent types.
	FieldSet *config.FieldSet

	// ChainID is the session's chain. Set by the session executor; used for
	// per-chain metrics.
	ChainID string

	// Chat context (nil for non-chat sessions)
	ChatContext *ChatContext

	// Sub-agent context (nil for non-sub-agents). Same pattern as ChatContext.
	// Set when the agent was dispatched by an orchestrator.
	SubAgent *SubAgentContext

	// SubAgentCollector provides push-based delivery of completed sub-agent
	// results. nil for non-orchestrator agents — all drain/wait code is skipped.
	// Implemented by orchestrator.ResultCollector; interface avoids agent↔orchestrator cycle.
	SubAgentCollector SubAgentResultCollector

	// SubAgentCatalog lists agents available for orchestrator dispatch.
	// Used by the prompt builder to include the catalog in the system prompt.
	SubAgentCatalog []config.SubAgentEntry

	// FailedServers maps serverID → error message for MCP servers that
	// failed to initialize. Used by the prompt builder to warn the LLM.
	// nil when all servers initialized successfully.
	FailedServers map[string]string

	// MemoryBriefing holds pre-retrieved memories for Tier 4 prompt injection.
	// nil when memory is disabled or no relevant memories exist.
	MemoryBriefing *MemoryBriefing

	// LLMProviders is the named LLM provider registry. Used to resolve an
	// optional summarization provider. Scoring / reflector leave this nil.
	LLMProviders *config.LLMProviderRegistry

	// DefaultSummarization is defaults.summarization (may be nil). Only
	// llm_provider / llm_backend are inherited; enablement stays per-server.
	DefaultSummarization *config.SummarizationConfig

	// SummarizationFallbackProviders is the resolved defaults.summarization.fallback_list.
	// Nil (selector unset) means walk the calling agent's ResolvedFallbackProviders.
	// Non-nil, including empty, is the summarization-local walk.
	SummarizationFallbackProviders []ResolvedFallbackEntry

	// SummarizationSticky is summarization-local failover, keyed by resolved
	// primary provider name. Lazily initialized by summarize.go; never written
	// by tryFallback. A later tool result whose primary is still Flash starts
	// on the sticky provider instead of retrying a downed primary. Cleared when
	// the primary itself answers again.
	SummarizationSticky map[string]ResolvedSummarizationLLM
}

// ServiceBundle groups all service dependencies needed during execution.
type ServiceBundle struct {
	Timeline    *services.TimelineService
	Message     *services.MessageService
	Interaction *services.InteractionService
	Stage       *services.StageService
}

// ResolvedFallbackEntry is a pre-resolved fallback provider with its full config.
// Built during config resolution so the controller never needs registry access.
type ResolvedFallbackEntry struct {
	ProviderName string
	Backend      config.LLMBackend
	Config       *config.LLMProviderConfig
}

// ResolvedSummarizationLLM is the provider used for a tool-result summary call.
// Provider is a clone with NativeTools cleared so google-native cannot attach
// search/url_context on a text-only summarization Generate.
type ResolvedSummarizationLLM struct {
	Provider     *config.LLMProviderConfig
	ProviderName string
	Backend      config.LLMBackend
}

// ResolvedAgentConfig is the fully-resolved configuration for an agent execution.
// All hierarchy levels (defaults → chain → stage → agent) have been applied.
type ResolvedAgentConfig struct {
	AgentName          string
	Type               config.AgentType  // Determines controller + wrapper selection
	LLMBackend         config.LLMBackend // Determines SDK path (sent as-is to LLM service)
	LLMProvider        *config.LLMProviderConfig
	LLMProviderName    string // The resolved provider key (for observability / DB records)
	MaxIterations      int
	IterationTimeout   time.Duration // Overall per-iteration ceiling (default: 6m)
	LLMCallTimeout     time.Duration // Per-LLM-streaming-call timeout (default: 5m)
	ToolCallTimeout    time.Duration // Per-MCP-tool-call timeout (default: 1m)
	MCPServers         []string
	CustomInstructions string

	// Fallback providers to try when the primary provider fails (ordered by preference)
	FallbackProviders []config.FallbackProviderEntry
	// Pre-resolved fallback provider configs (parallel to FallbackProviders)
	ResolvedFallbackProviders []ResolvedFallbackEntry

	// Adaptive timeout: max wait for the first streaming chunk (default: 120s)
	InitialResponseTimeout time.Duration
	// Adaptive timeout: max gap between consecutive chunks (default: 60s)
	StallTimeout time.Duration

	// RequiresNativeTools is true when the agent definition declares NativeTools
	// with at least one enabled tool. Such agents MUST run on a google-native
	// backend — incompatible fallback entries are skipped at runtime.
	RequiresNativeTools bool

	// NativeToolsOverride is the per-alert native tools override (nil = use provider defaults).
	// Set by the session executor when the alert provides an MCP selection with native_tools.
	NativeToolsOverride *models.NativeToolsConfig

	// RequiredSkillContent: skill bodies injected into the system prompt at Tier 2.5.
	// Pre-resolved at config resolution time.
	RequiredSkillContent []ResolvedSkill

	// OnDemandSkills: skills available via load_skill tool.
	// Names + descriptions for the catalog prompt (Tier 2.6). Bodies loaded on tool call.
	OnDemandSkills []SkillCatalogEntry

	// PromptCachingEnabled is cluster-wide system.prompt_caching.enabled
	// (default true). Copied from config at resolve time; not per-agent YAML.
	PromptCachingEnabled bool
}

// ResolvedSkill is a skill whose full body has been resolved from the registry.
// Used for required skills that are injected directly into the system prompt.
type ResolvedSkill struct {
	Name string
	Body string
}

// SkillCatalogEntry is a lightweight skill reference for the on-demand catalog.
// Only name and description are included; the body is loaded via load_skill.
type SkillCatalogEntry struct {
	Name        string
	Description string
}

// ModelName returns the configured model from the resolved LLM provider, or "".
func (c *ResolvedAgentConfig) ModelName() string {
	if c == nil || c.LLMProvider == nil {
		return ""
	}
	return c.LLMProvider.Model
}

// OnDemandSkillNameSet returns the set of on-demand skill names for use as
// the allowedNames parameter when constructing a SkillToolExecutor.
func (r *ResolvedAgentConfig) OnDemandSkillNameSet() map[string]struct{} {
	names := make(map[string]struct{}, len(r.OnDemandSkills))
	for _, s := range r.OnDemandSkills {
		names[s.Name] = struct{}{}
	}
	return names
}

// PromptBuilder builds all prompt text for agent controllers.
// Implemented by prompt.PromptBuilder; defined as interface here to
// avoid a circular import between pkg/agent and pkg/agent/prompt.
type PromptBuilder interface {
	BuildFunctionCallingMessages(execCtx *ExecutionContext, prevStageContext string) []ConversationMessage
	BuildSynthesisMessages(execCtx *ExecutionContext, prevStageContext string) []ConversationMessage
	BuildForcedConclusionPrompt(iteration int, reason WrapUpReason) string
	BuildMCPSummarizationSystemPrompt(serverName, toolName string, maxSummaryTokens int) string
	BuildMCPSummarizationUserPrompt(conversationContext, serverName, toolName, resultText string) string
	BuildExecutiveSummarySystemPrompt() string
	BuildExecutiveSummaryUserPrompt(finalAnalysis string, labelMap config.LabelMap) string
	BuildExecutiveSummaryLabelsReminderPrompt(labelMap config.LabelMap) string
	BuildFieldExtractionSystemPrompt() string
	BuildFieldExtractionUserPrompt(finalAnalysis, alertData string, labels []string, set config.FieldSet, fields []config.FieldSpec) string
	BuildFieldExtractionReminderPrompt(problem string, fields []config.FieldSpec) string
	BuildComposeSystemPrompt() string
	BuildComposeUserPrompt(upstreamReport, actionMemo string) string
	BuildScoringSystemPrompt() string
	BuildScoringInitialPrompt(sessionInvestigationContext, outputSchema string) string
	BuildScoringOutputSchemaReminderPrompt(outputSchema string) string
	BuildScoringToolImprovementReportPrompt() string
	MCPServerRegistry() *config.MCPServerRegistry
}

// EventPublisher publishes events for WebSocket delivery.
// Implemented by events.EventPublisher; defined as interface here to
// avoid a circular import between pkg/agent and pkg/events and to
// enable testing with mocks.
//
// Each method accepts a specific typed payload struct — no untyped maps or any.
type EventPublisher interface {
	PublishTimelineCreated(ctx context.Context, sessionID string, payload events.TimelineCreatedPayload) error
	PublishTimelineCompleted(ctx context.Context, sessionID string, payload events.TimelineCompletedPayload) error
	PublishStreamChunk(ctx context.Context, sessionID string, payload events.StreamChunkPayload) error
	PublishSessionStatus(ctx context.Context, sessionID string, payload events.SessionStatusPayload) error
	PublishStageStatus(ctx context.Context, sessionID string, payload events.StageStatusPayload) error
	PublishChatCreated(ctx context.Context, sessionID string, payload events.ChatCreatedPayload) error
	PublishInteractionCreated(ctx context.Context, sessionID string, payload events.InteractionCreatedPayload) error
	PublishSessionProgress(ctx context.Context, payload events.SessionProgressPayload) error
	PublishExecutionProgress(ctx context.Context, sessionID string, payload events.ExecutionProgressPayload) error
	PublishExecutionStatus(ctx context.Context, sessionID string, payload events.ExecutionStatusPayload) error
	PublishReviewStatus(ctx context.Context, sessionID string, payload events.ReviewStatusPayload) error
	PublishSessionScoreUpdated(ctx context.Context, sessionID string, payload events.SessionScoreUpdatedPayload) error
	PublishSessionPostInvestigationUpdated(ctx context.Context, sessionID string, payload events.SessionPostInvestigationUpdatedPayload) error
}

// SubAgentResultCollector provides push-based delivery of completed sub-agent
// results to the controller. Implemented by orchestrator.ResultCollector;
// defined as interface here to avoid a circular import between pkg/agent
// and pkg/agent/orchestrator.
type SubAgentResultCollector interface {
	// TryDrainResult returns a formatted sub-agent result as a conversation
	// message without blocking. Returns (msg, true) if a result was available,
	// (zero, false) otherwise.
	TryDrainResult() (ConversationMessage, bool)

	// WaitForResult blocks until a sub-agent result is available or the
	// context is cancelled.
	WaitForResult(ctx context.Context) (ConversationMessage, error)

	// HasPending returns true if any dispatched sub-agents haven't delivered
	// results yet.
	HasPending() bool
}

// MemoryBriefing carries pre-retrieved memories for auto-injection into the
// agent's system prompt (Tier 4) and for excluding from tool search results.
type MemoryBriefing struct {
	Memories    []MemoryHint
	InjectedIDs []string
}

// MemoryHint is a single memory formatted for prompt injection.
type MemoryHint struct {
	ID       string
	Content  string
	Category string
	Valence  string
	Score    float64 // ranking score from retrieval
	AgeLabel string  // pre-computed, e.g. "learned 3 days ago" or "learned 6 months ago, updated 1 day ago"
}

// ChatContext carries chat-specific data for controllers.
type ChatContext struct {
	UserQuestion         string
	InvestigationContext string
}

// SubAgentContext carries sub-agent-specific data for controllers and prompt
// builders. Same pattern as ChatContext — nil for non-sub-agents.
type SubAgentContext struct {
	Task         string // Task assigned by the orchestrator
	ParentExecID string // Parent orchestrator's execution ID
}
