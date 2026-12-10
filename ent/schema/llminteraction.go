package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// LLMInteraction holds the schema definition for the LLMInteraction entity (Layer 3).
// Full technical details for LLM calls (Debug Tab - Observability).
type LLMInteraction struct {
	ent.Schema
}

// Fields of the LLMInteraction.
func (LLMInteraction) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			StorageKey("interaction_id").
			Unique().
			Immutable(),
		field.String("session_id").
			Immutable(),
		field.String("stage_id").
			Optional().
			Nillable().
			Immutable().
			Comment("Nil for session-level interactions (e.g. executive summary)"),
		field.String("execution_id").
			Optional().
			Nillable().
			Immutable().
			Comment("Which agent; nil for session-level interactions"),

		// Timing
		field.Time("created_at").
			Default(time.Now).
			Immutable(),

		// Interaction Details
		field.Enum("interaction_type").
			Values("iteration", "final_analysis", "executive_summary", "chat_response", "summarization", "synthesis", "forced_conclusion", "scoring", "memory_extraction", "composition", "field_extraction"),
		field.String("model_name").
			Comment("e.g., 'gemini-2.0-flash-thinking-exp'"),
		field.String("reasoning_effort").
			Optional().
			Nillable().
			Comment("Effective reasoning effort at call time; NULL when unset or recorded before the field existed"),

		// Conversation Context (links to Message table)
		field.String("last_message_id").
			Optional().
			Nillable().
			Comment("Last message sent to LLM"),

		// Full API Details
		field.JSON("llm_request", map[string]interface{}{}).
			Comment("Full API request payload"),
		field.JSON("llm_response", map[string]interface{}{}).
			Comment("Full API response payload"),
		field.Text("thinking_content").
			Optional().
			Nillable().
			Comment("Native thinking (Gemini)"),
		field.JSON("response_metadata", map[string]interface{}{}).
			Optional().
			Comment("Grounding, tool usage, etc."),

		// Metrics & Result
		field.Int("input_tokens").
			Optional().
			Nillable(),
		field.Int("output_tokens").
			Optional().
			Nillable(),
		field.Int("total_tokens").
			Optional().
			Nillable(),
		field.Int("thinking_tokens").
			Optional().
			Nillable().
			Comment("Provider thinking/reasoning tokens when reported (e.g. Google native)"),
		field.Int("cache_read_tokens").
			Optional().
			Nillable().
			Comment("Provider cache-hit tokens when reported"),
		field.Int("cache_creation_tokens").
			Optional().
			Nillable().
			Comment("Provider cache-write tokens when reported"),
		field.Float("estimated_cost_usd").
			Optional().
			Nillable().
			Comment("Point-in-time list-price estimate; null if unpriced or estimation disabled"),
		field.Int("duration_ms").
			Optional().
			Nillable(),
		field.String("error_message").
			Optional().
			Nillable().
			Comment("null = success, not-null = failed"),
	}
}

// Edges of the LLMInteraction.
func (LLMInteraction) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("session", AlertSession.Type).
			Ref("llm_interactions").
			Field("session_id").
			Unique().
			Required().
			Immutable(),
		edge.From("stage", Stage.Type).
			Ref("llm_interactions").
			Field("stage_id").
			Unique().
			Immutable(),
		edge.From("agent_execution", AgentExecution.Type).
			Ref("llm_interactions").
			Field("execution_id").
			Unique().
			Immutable(),
		edge.From("last_message", Message.Type).
			Ref("llm_interactions").
			Field("last_message_id").
			Unique(),
		edge.To("timeline_events", TimelineEvent.Type),
	}
}

// Indexes of the LLMInteraction.
func (LLMInteraction) Indexes() []ent.Index {
	return []ent.Index{
		// Agent's LLM calls chronologically (NULL execution_id excluded by DB)
		index.Fields("execution_id", "created_at"),
		// Stage's LLM calls (NULL stage_id excluded by DB)
		index.Fields("stage_id", "created_at"),
		// Session-level interactions (e.g. executive summary)
		index.Fields("session_id", "created_at"),
	}
}
