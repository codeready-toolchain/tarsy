// Package events provides real-time event delivery via WebSocket and
// PostgreSQL NOTIFY/LISTEN for cross-pod distribution.
//
// ════════════════════════════════════════════════════════════════
// Timeline Event Lifecycle Patterns
// ════════════════════════════════════════════════════════════════
//
// Timeline events follow one of two lifecycle patterns. Clients
// differentiate them by the "status" field in the created payload.
//
// Pattern 1 — STREAMING (status: "streaming"):
//
//	timeline_event.created   {status: "streaming", content: ""}
//	stream.chunk             {delta: "..."}  (repeated, not persisted)
//	timeline_event.completed {status: "completed", content: "full text"}
//
//	The event is created empty while the LLM is still producing output.
//	Deltas arrive via stream.chunk (transient — lost on reconnect, but
//	the final content is delivered by the completed event). Clients
//	concatenate deltas locally for a live typing effect.
//
//	Event types using this pattern:
//	  - llm_thinking  (all strategies — thinking text streams)
//	  - llm_response  (all strategies — assistant text streams)
//	  - llm_tool_call (tool execution in progress → completed with result)
//	  - mcp_tool_summary (summarization LLM call streams)
//
// Pattern 2 — FIRE-AND-FORGET (status: "completed"):
//
//	timeline_event.created   {status: "completed", content: "full text"}
//
//	The event is created with its final content in a single message.
//	There is NO subsequent timeline_event.completed — this IS the
//	terminal state. Clients should render the content immediately.
//
//	Event types using this pattern:
//	  - final_analysis   (all strategies — the agent's conclusion)
//	  - llm_thinking     (when EventPublisher is nil — the controller
//	                      creates the event directly with full content;
//	                      when streaming is active, llm_thinking uses
//	                      Pattern 1 instead)
//
// Note: executive_summary is a DB-only timeline event. It is NOT
// published via WebSocket. See pkg/queue/executor.go for details.
//
// ════════════════════════════════════════════════════════════════
package events

// Persistent event types (stored in DB + NOTIFY).
const (
	// Timeline event lifecycle — see package doc for the two lifecycle patterns.
	EventTypeTimelineCreated   = "timeline_event.created"
	EventTypeTimelineCompleted = "timeline_event.completed"

	// Session lifecycle
	EventTypeSessionStatus = "session.status"

	// Stage lifecycle — single event type for all stage status transitions
	EventTypeStageStatus = "stage.status"

	// Review workflow lifecycle
	EventTypeReviewStatus = "review.status"
)

// Stage lifecycle status values (used in StageStatusPayload.Status).
const (
	StageStatusStarted   = "started"
	StageStatusCompleted = "completed"
	StageStatusFailed    = "failed"
	StageStatusTimedOut  = "timed_out"
	StageStatusCancelled = "cancelled"
)

// ScoringStatus represents the state of a session's scoring evaluation.
type ScoringStatus string

// Possible ScoringStatus values for session.score_updated payloads.
const (
	ScoringStatusInProgress ScoringStatus = "in_progress" // LLM evaluation is running
	ScoringStatusMemorizing ScoringStatus = "memorizing"  // memory extraction after scoring
	ScoringStatusCompleted  ScoringStatus = "completed"   // scoring finished successfully
	ScoringStatusFailed     ScoringStatus = "failed"      // scoring encountered an error
)

// Chat event types (stored in DB + NOTIFY).
const (
	EventTypeChatCreated = "chat.created"
)

// Interaction event types (stored in DB + NOTIFY).
const (
	// Fired when an LLM or MCP interaction record is saved to DB.
	// Lightweight notification for trace view live updates (event-notification → REST re-fetch).
	EventTypeInteractionCreated = "interaction.created"
)

// InteractionType values for interaction.created payloads.
const (
	InteractionTypeLLM = "llm"
	InteractionTypeMCP = "mcp"
)

// Transient event types (NOTIFY only, no DB persistence).
const (
	// LLM streaming chunks — high-frequency, ephemeral.
	EventTypeStreamChunk = "stream.chunk"

	// Session-level progress — published to GlobalSessionsChannel.
	// Used by active alerts panel for current stage and high-level status.
	EventTypeSessionProgress = "session.progress"

	// Execution-level progress — published to SessionChannel(sessionID).
	// Used by session detail page for per-agent progress phases.
	EventTypeExecutionProgress = "execution.progress"

	// Execution-level status — published to SessionChannel(sessionID).
	// Fired when an agent execution transitions to a new status (active, completed, failed, etc.).
	// Allows the frontend to update individual agent cards independently of stage completion.
	EventTypeExecutionStatus = "execution.status"

	// Score updated — published to GlobalSessionsChannel when scoring starts or finishes.
	// Allows the dashboard session list to refresh and show the spinner / final score.
	EventTypeSessionScoreUpdated = "session.score_updated"

	// Post-investigation updated — published to GlobalSessionsChannel when a
	// post-investigation stage starts or finishes. Allows the dashboard session
	// list to refresh and show the spinner on the post-investigation badge.
	EventTypeSessionPostInvestigationUpdated = "session.post_investigation_updated"
)

// ProgressPhase values for execution-level progress events.
const (
	ProgressPhaseInvestigating = "investigating"
	ProgressPhaseRemediating   = "remediating"
	ProgressPhaseGatheringInfo = "gathering_info"
	ProgressPhaseDistilling    = "distilling"
	ProgressPhaseConcluding    = "concluding"
	ProgressPhaseSynthesizing  = "synthesizing"
	ProgressPhaseFinalizing    = "finalizing"
	ProgressPhaseAmending      = "amending"
)

// GlobalSessionsChannel is the channel for session-level status events.
// The session list page subscribes to this for real-time updates.
const GlobalSessionsChannel = "sessions"

// CancellationsChannel is the backend-to-backend channel for cross-pod
// session cancellation. All pods LISTEN on this channel; the cancel handler
// publishes the session ID as payload. The owning pod cancels the context.
const CancellationsChannel = "cancellations"

// SessionChannel returns the channel name for a specific session's events.
// Format: "session:{session_id}"
func SessionChannel(sessionID string) string {
	return "session:" + sessionID
}

// ClientMessage is the JSON structure for client → server WebSocket messages.
type ClientMessage struct {
	Action      string `json:"action"`                  // "subscribe", "unsubscribe", "catchup", "ping"
	Channel     string `json:"channel,omitempty"`       // Channel name (e.g., "session:abc-123")
	LastEventID *int   `json:"last_event_id,omitempty"` // For catchup
}
