package services

import (
	"context"
	stdsql "database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"entgo.io/ent/dialect/sql"
	"github.com/codeready-toolchain/tarsy/ent"
	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/ent/alertsession"
	"github.com/codeready-toolchain/tarsy/ent/llminteraction"
	"github.com/codeready-toolchain/tarsy/ent/mcpinteraction"
	"github.com/codeready-toolchain/tarsy/ent/schema"
	"github.com/codeready-toolchain/tarsy/ent/sessionreviewactivity"
	"github.com/codeready-toolchain/tarsy/ent/sessionscore"
	"github.com/codeready-toolchain/tarsy/ent/stage"
	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/models"
	"github.com/google/uuid"
)

// SessionService manages alert session lifecycle
type SessionService struct {
	client                *ent.Client
	chainRegistry         *config.ChainRegistry
	mcpServerRegistry     *config.MCPServerRegistry
	costEstimationEnabled bool // default true (YAML default); override via SetCostEstimationEnabled
}

// NewSessionService creates a new SessionService with configuration registries
func NewSessionService(client *ent.Client, chainRegistry *config.ChainRegistry, mcpServerRegistry *config.MCPServerRegistry) *SessionService {
	if chainRegistry == nil || mcpServerRegistry == nil {
		panic("NewSessionService: chainRegistry and mcpServerRegistry must not be nil")
	}
	return &SessionService{
		client:                client,
		chainRegistry:         chainRegistry,
		mcpServerRegistry:     mcpServerRegistry,
		costEstimationEnabled: true,
	}
}

// SetCostEstimationEnabled controls whether session/execution responses include cost fields.
func (s *SessionService) SetCostEstimationEnabled(enabled bool) {
	s.costEstimationEnabled = enabled
}

// CostEstimationEnabled reports whether cost fields are included in API responses.
func (s *SessionService) CostEstimationEnabled() bool {
	return s.costEstimationEnabled
}

// CreateSession creates a new alert session with initial stage and agent execution
func (s *SessionService) CreateSession(_ context.Context, req models.CreateSessionRequest) (*ent.AlertSession, error) {
	// Validate input
	if req.SessionID == "" {
		return nil, NewValidationError("session_id", "required")
	}
	if req.AlertData == "" {
		return nil, NewValidationError("alert_data", "required")
	}
	if req.AgentType == "" {
		return nil, NewValidationError("agent_type", "required")
	}
	if req.ChainID == "" {
		return nil, NewValidationError("chain_id", "required")
	}

	// Validate chain exists in configuration (NEW)
	if _, err := s.chainRegistry.Get(req.ChainID); err != nil {
		return nil, NewValidationError("chain_id", fmt.Sprintf("invalid chain '%s': %v", req.ChainID, err))
	}

	// Validate MCP override if provided (NEW)
	if req.MCPSelection != nil {
		if err := s.validateMCPOverride(req.MCPSelection); err != nil {
			return nil, NewValidationError("mcp_selection", fmt.Sprintf("invalid: %v", err))
		}
	}

	// Use background context with timeout for critical write
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to start transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Convert MCP selection to JSON if provided
	var mcpSelectionJSON map[string]any
	if req.MCPSelection != nil {
		mcpBytes, err := json.Marshal(req.MCPSelection)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal mcp_selection: %w", err)
		}
		if err := json.Unmarshal(mcpBytes, &mcpSelectionJSON); err != nil {
			return nil, fmt.Errorf("failed to unmarshal mcp_selection: %w", err)
		}
	}

	// Create session
	// Note: created_at is set automatically by schema default
	// started_at will be set by the worker when it claims the session
	sessionBuilder := tx.AlertSession.Create().
		SetID(req.SessionID).
		SetAlertData(req.AlertData).
		SetAgentType(req.AgentType).
		SetChainID(req.ChainID).
		SetStatus(alertsession.StatusPending)

	if req.AlertType != "" {
		sessionBuilder.SetAlertType(req.AlertType)
	}
	if req.Author != "" {
		sessionBuilder.SetAuthor(req.Author)
	}
	if req.RunbookURL != "" {
		sessionBuilder.SetRunbookURL(req.RunbookURL)
	}
	if mcpSelectionJSON != nil {
		sessionBuilder.SetMcpSelection(mcpSelectionJSON)
	}
	if req.SessionMetadata != nil {
		sessionBuilder.SetSessionMetadata(req.SessionMetadata)
	}

	session, err := sessionBuilder.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return nil, ErrAlreadyExists
		}
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	// Create initial stage (stage 0)
	stageID := uuid.New().String()
	stg, err := tx.Stage.Create().
		SetID(stageID).
		SetSessionID(session.ID).
		SetStageName("Initial Analysis").
		SetStageIndex(0).
		SetExpectedAgentCount(1).
		SetStatus(stage.StatusPending).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create initial stage: %w", err)
	}

	// Create initial agent execution
	executionID := uuid.New().String()
	_, err = tx.AgentExecution.Create().
		SetID(executionID).
		SetStageID(stg.ID).
		SetSessionID(session.ID).
		SetAgentName(req.AgentType). // Use agent_type as initial agent name
		SetAgentIndex(1).
		SetStatus(agentexecution.StatusPending).
		SetLlmBackend(string(config.LLMBackendLangChain)). // Default LLM backend
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create initial agent execution: %w", err)
	}

	// Update session with current stage
	session, err = session.Update().
		SetCurrentStageIndex(0).
		SetCurrentStageID(stg.ID).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to update session current stage: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	return session, nil
}

// GetSession retrieves a session by ID with optional edge loading
func (s *SessionService) GetSession(ctx context.Context, sessionID string, withEdges bool) (*ent.AlertSession, error) {
	query := s.client.AlertSession.Query().Where(alertsession.IDEQ(sessionID))

	if withEdges {
		query = query.
			WithStages(func(q *ent.StageQuery) {
				q.WithAgentExecutions().Order(ent.Asc(stage.FieldStageIndex))
			}).
			WithChat()
	}

	session, err := query.Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	return session, nil
}

// ListSessions lists sessions with filtering and pagination
func (s *SessionService) ListSessions(ctx context.Context, filters models.SessionFilters) (*models.SessionListResponse, error) {
	query := s.client.AlertSession.Query()

	// Apply filters
	if filters.Status != "" {
		query = query.Where(alertsession.StatusEQ(alertsession.Status(filters.Status)))
	}
	if filters.AgentType != "" {
		query = query.Where(alertsession.AgentTypeEQ(filters.AgentType))
	}
	if filters.AlertType != "" {
		query = query.Where(alertsession.AlertTypeEQ(filters.AlertType))
	}
	if filters.ChainID != "" {
		query = query.Where(alertsession.ChainIDEQ(filters.ChainID))
	}
	if filters.Author != "" {
		query = query.Where(alertsession.AuthorEQ(filters.Author))
	}
	if filters.StartedAt != nil {
		query = query.Where(alertsession.StartedAtGTE(*filters.StartedAt))
	}
	if filters.StartedBefore != nil {
		query = query.Where(alertsession.StartedAtLT(*filters.StartedBefore))
	}
	if !filters.IncludeDeleted {
		query = query.Where(alertsession.DeletedAtIsNil())
	}

	// Count total
	totalCount, err := query.Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to count sessions: %w", err)
	}

	// Apply pagination
	limit := filters.Limit
	if limit <= 0 {
		limit = 20 // Default
	}
	offset := filters.Offset
	if offset < 0 {
		offset = 0
	}

	// Get sessions
	// Order by created_at (submission time) for consistent ordering
	sessions, err := query.
		Limit(limit).
		Offset(offset).
		Order(ent.Desc(alertsession.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list sessions: %w", err)
	}

	return &models.SessionListResponse{
		Sessions:   sessions,
		TotalCount: totalCount,
		Limit:      limit,
		Offset:     offset,
	}, nil
}

// UpdateSessionStatus updates a session's status
func (s *SessionService) UpdateSessionStatus(_ context.Context, sessionID string, status alertsession.Status) error {
	// Use background context with timeout for critical write
	writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	update := s.client.AlertSession.UpdateOneID(sessionID).
		SetStatus(status).
		SetLastInteractionAt(time.Now())

	if status == alertsession.StatusCompleted ||
		status == alertsession.StatusFailed ||
		status == alertsession.StatusCancelled ||
		status == alertsession.StatusTimedOut {
		update = update.SetCompletedAt(time.Now())
	}

	err := update.Exec(writeCtx)
	if err != nil {
		if ent.IsNotFound(err) {
			return ErrNotFound
		}
		return fmt.Errorf("failed to update session status: %w", err)
	}

	return nil
}

// FindOrphanedSessions finds sessions stuck in-progress past timeout
func (s *SessionService) FindOrphanedSessions(ctx context.Context, timeoutDuration time.Duration) ([]*ent.AlertSession, error) {
	threshold := time.Now().Add(-timeoutDuration)

	sessions, err := s.client.AlertSession.Query().
		Where(
			alertsession.StatusEQ(alertsession.StatusInProgress),
			alertsession.LastInteractionAtNotNil(),
			alertsession.LastInteractionAtLT(threshold),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to find orphaned sessions: %w", err)
	}

	return sessions, nil
}

// CancelSession requests cancellation of a pending or in-progress session.
// pending → cancelled immediately (with completed_at and auto-review).
// in_progress → cancelling; the owning worker observes the cancelled context
// and writes terminal cancelled. Returns the status written on success.
func (s *SessionService) CancelSession(_ context.Context, sessionID, cancelledBy string, cancelReason *string) (alertsession.Status, error) {
	bgCtx, cancel := context.WithTimeoutCause(
		context.Background(), 5*time.Second,
		fmt.Errorf("cancel session %s: db write timed out", sessionID),
	)
	defer cancel()

	now := time.Now()
	pendingCount, err := s.client.AlertSession.Update().
		Where(
			alertsession.IDEQ(sessionID),
			alertsession.StatusEQ(alertsession.StatusPending),
		).
		SetStatus(alertsession.StatusCancelled).
		SetCancelledBy(cancelledBy).
		SetNillableCancelReason(cancelReason).
		SetCompletedAt(now).
		SetReviewStatus(alertsession.ReviewStatusReviewed).
		SetReviewedAt(now).
		Save(bgCtx)
	if err != nil {
		return "", fmt.Errorf("failed to cancel pending session: %w", err)
	}
	if pendingCount > 0 {
		return alertsession.StatusCancelled, nil
	}

	inProgressCount, err := s.client.AlertSession.Update().
		Where(
			alertsession.IDEQ(sessionID),
			alertsession.StatusEQ(alertsession.StatusInProgress),
		).
		SetStatus(alertsession.StatusCancelling).
		SetCancelledBy(cancelledBy).
		SetNillableCancelReason(cancelReason).
		Save(bgCtx)
	if err != nil {
		return "", fmt.Errorf("failed to cancel session: %w", err)
	}
	if inProgressCount > 0 {
		return alertsession.StatusCancelling, nil
	}

	exists, err := s.client.AlertSession.Query().
		Where(alertsession.IDEQ(sessionID)).
		Exist(bgCtx)
	if err != nil {
		return "", fmt.Errorf("failed to check session existence: %w", err)
	}
	if !exists {
		return "", ErrNotFound
	}
	return "", ErrNotCancellable
}

// SoftDeleteOldSessions soft deletes sessions older than retention period.
// Targets two categories:
//   - Completed/terminal sessions where completed_at < cutoff
//   - Pending sessions where created_at < cutoff (never claimed, safety net)
func (s *SessionService) SoftDeleteOldSessions(_ context.Context, retentionDays int) (int, error) {
	if retentionDays <= 0 {
		return 0, fmt.Errorf("retention_days must be positive, got %d", retentionDays)
	}

	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)

	deleteCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	count, err := s.client.AlertSession.Update().
		Where(
			alertsession.DeletedAtIsNil(),
			alertsession.Or(
				alertsession.CompletedAtLT(cutoff),
				alertsession.And(
					alertsession.StatusEQ(alertsession.StatusPending),
					alertsession.CreatedAtLT(cutoff),
				),
			),
		).
		SetDeletedAt(time.Now()).
		Save(deleteCtx)
	if err != nil {
		return 0, fmt.Errorf("failed to soft delete sessions: %w", err)
	}

	return count, nil
}

// RestoreSession restores a soft-deleted session
func (s *SessionService) RestoreSession(_ context.Context, sessionID string) error {
	// Use background context with timeout
	restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := s.client.AlertSession.UpdateOneID(sessionID).
		ClearDeletedAt().
		Exec(restoreCtx)
	if err != nil {
		if ent.IsNotFound(err) {
			return ErrNotFound
		}
		return fmt.Errorf("failed to restore session: %w", err)
	}

	return nil
}

// SearchSessions performs full-text search on alert_data and final_analysis
func (s *SessionService) SearchSessions(ctx context.Context, query string, limit int) ([]*ent.AlertSession, error) {
	if limit <= 0 {
		limit = 20
	}

	sessions, err := s.client.AlertSession.Query().
		Where(alertsession.DeletedAtIsNil()).
		Where(func(sel *sql.Selector) {
			sel.Where(sql.Or(
				sql.ExprP("to_tsvector('english', alert_data) @@ plainto_tsquery($1)", query),
				sql.ExprP("to_tsvector('english', COALESCE(final_analysis, '')) @@ plainto_tsquery($2)", query),
			))
		}).
		Limit(limit).
		Order(ent.Desc(alertsession.FieldCreatedAt)).
		All(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to search sessions: %w", err)
	}

	return sessions, nil
}

// GetSessionDetail returns an enriched session detail DTO with computed fields.
func (s *SessionService) GetSessionDetail(ctx context.Context, sessionID string) (*models.SessionDetailResponse, error) {
	session, err := s.client.AlertSession.Query().
		Where(alertsession.IDEQ(sessionID), alertsession.DeletedAtIsNil()).
		WithStages(func(q *ent.StageQuery) {
			q.Order(ent.Asc(stage.FieldStageIndex))
			q.WithAgentExecutions(func(eq *ent.AgentExecutionQuery) {
				eq.Where(agentexecution.ParentExecutionIDIsNil())
				eq.Order(ent.Asc(agentexecution.FieldAgentIndex))
				eq.WithSubAgents(func(sq *ent.AgentExecutionQuery) {
					sq.Order(ent.Asc(agentexecution.FieldAgentIndex))
				})
			})
		}).
		WithChat().
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	// Compute token and interaction stats via aggregate queries.
	llmStats, err := s.aggregateLLMStats(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	mcpCount, err := s.countMCPInteractions(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	// Aggregate per-execution usage stats in a single query.
	execStats, err := s.aggregateExecutionUsageStats(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	// Batch-load provider_fallback timeline events for enriching execution overviews.
	// Non-critical: log and continue with empty map if this fails.
	fallbackMeta, err := s.loadFallbackMetadata(ctx, sessionID)
	if err != nil {
		slog.Warn("Failed to load fallback metadata, continuing without it",
			"session_id", sessionID, "error", err)
		fallbackMeta = nil
	}

	// Compute stage stats.
	totalStages := len(session.Edges.Stages)
	completedStages := 0
	failedStages := 0
	hasParallel := false
	hasActionStages := false
	var actionsExecuted *bool

	stages := make([]models.StageOverview, 0, totalStages)
	for _, stg := range session.Edges.Stages {
		if stg.Status == stage.StatusCompleted {
			completedStages++
		}
		if stg.Status == stage.StatusFailed {
			failedStages++
		}
		if stg.ParallelType != nil {
			hasParallel = true
		}
		if stg.StageType == stage.StageTypeAction && stg.ActionsExecuted != nil {
			hasActionStages = true
			if actionsExecuted == nil || *stg.ActionsExecuted {
				actionsExecuted = stg.ActionsExecuted
			}
		}

		var pt *string
		if stg.ParallelType != nil {
			s := string(*stg.ParallelType)
			pt = &s
		}

		// Build execution overviews for this stage.
		// The query already filters for top-level executions only;
		// sub-agents are nested via the SubAgents field.
		var execOverviews []models.ExecutionOverview
		if stg.Edges.AgentExecutions != nil {
			execOverviews = make([]models.ExecutionOverview, 0, len(stg.Edges.AgentExecutions))
			for _, exec := range stg.Edges.AgentExecutions {
				overview := buildExecutionOverview(exec, execStats, fallbackMeta, s.costEstimationEnabled)
				rolled := execStats[exec.ID]

				if exec.Edges.SubAgents != nil {
					overview.SubAgents = make([]models.ExecutionOverview, 0, len(exec.Edges.SubAgents))
					for _, sub := range exec.Edges.SubAgents {
						subOverview := buildExecutionOverview(sub, execStats, fallbackMeta, s.costEstimationEnabled)
						overview.InputTokens += subOverview.InputTokens
						overview.OutputTokens += subOverview.OutputTokens
						overview.TotalTokens += subOverview.TotalTokens
						subStats := execStats[sub.ID]
						rolled.Cost += subStats.Cost
						rolled.TokenBearing += subStats.TokenBearing
						rolled.Priced += subStats.Priced
						overview.SubAgents = append(overview.SubAgents, subOverview)
					}
					if s.costEstimationEnabled {
						applyExecutionCostFields(&overview, rolled)
					}
				}

				execOverviews = append(execOverviews, overview)
			}
		}

		stages = append(stages, models.StageOverview{
			ID:                 stg.ID,
			StageName:          stg.StageName,
			StageIndex:         stg.StageIndex,
			StageType:          string(stg.StageType),
			Status:             string(stg.Status),
			ParallelType:       pt,
			ExpectedAgentCount: stg.ExpectedAgentCount,
			ReferencedStageID:  stg.ReferencedStageID,
			StartedAt:          stg.StartedAt,
			CompletedAt:        stg.CompletedAt,
			ActionsExecuted:    stg.ActionsExecuted,
			Executions:         execOverviews,
		})
	}

	// Compute chat info — enabled by default unless explicitly disabled in chain config.
	chatEnabled := true
	if chain, chainErr := s.chainRegistry.Get(session.ChainID); chainErr == nil {
		chatEnabled = chain.Chat.IsEnabled()
	}
	var chatID *string
	chatMessageCount := 0
	if session.Edges.Chat != nil {
		chatID = &session.Edges.Chat.ID
		count, countErr := session.Edges.Chat.QueryUserMessages().Count(ctx)
		if countErr != nil {
			return nil, fmt.Errorf("failed to count chat messages: %w", countErr)
		}
		chatMessageCount = count
	}

	// Compute duration.
	var durationMs *int64
	if session.StartedAt != nil && session.CompletedAt != nil {
		ms := session.CompletedAt.Sub(*session.StartedAt).Milliseconds()
		durationMs = &ms
	}

	// Map optional string fields — Ent uses string for optional fields with omitempty.
	var alertType *string
	if session.AlertType != "" {
		alertType = &session.AlertType
	}

	// Fetch scoring data: latest_score from the most recent COMPLETED row,
	// scoring_status from the most recent row (any status).
	var latestScore *int
	var scoringStatus *string
	var scoreID *string

	latestCompleted, err := s.client.SessionScore.Query().
		Where(
			sessionscore.SessionIDEQ(sessionID),
			sessionscore.StatusEQ(sessionscore.StatusCompleted),
		).
		Order(sessionscore.ByStartedAt(sql.OrderDesc())).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get latest completed score: %w", err)
	}
	if latestCompleted != nil {
		latestScore = latestCompleted.TotalScore
		scoreID = &latestCompleted.ID
	}

	latestRow, err := s.client.SessionScore.Query().
		Where(sessionscore.SessionIDEQ(sessionID)).
		Order(sessionscore.ByStartedAt(sql.OrderDesc())).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get latest scoring status: %w", err)
	}
	if latestRow != nil {
		status := string(latestRow.Status)
		scoringStatus = &status
		// If no completed score exists, use the latest row's ID for reference.
		if scoreID == nil {
			scoreID = &latestRow.ID
		}
	}

	var feedbackEdited bool
	var feedbackEditedBy *string
	var feedbackEditedAt *time.Time

	latestEdit, err := s.client.SessionReviewActivity.Query().
		Where(
			sessionreviewactivity.SessionID(sessionID),
			sessionreviewactivity.ActionEQ(sessionreviewactivity.ActionUpdateFeedback),
		).
		Order(sessionreviewactivity.ByCreatedAt(sql.OrderDesc())).
		First(ctx)
	if err != nil && !ent.IsNotFound(err) {
		return nil, fmt.Errorf("failed to check feedback edits: %w", err)
	}
	if latestEdit != nil {
		feedbackEdited = true
		feedbackEditedBy = &latestEdit.Actor
		feedbackEditedAt = &latestEdit.CreatedAt
	}

	resp := &models.SessionDetailResponse{
		ID:                      session.ID,
		AlertData:               session.AlertData,
		AlertType:               alertType,
		Status:                  string(session.Status),
		ChainID:                 session.ChainID,
		Author:                  session.Author,
		CancelledBy:             session.CancelledBy,
		CancelReason:            session.CancelReason,
		ErrorMessage:            session.ErrorMessage,
		FinalAnalysis:           session.FinalAnalysis,
		ExecutiveSummary:        session.ExecutiveSummary,
		ExecutiveSummaryError:   session.ExecutiveSummaryError,
		Labels:                  session.Labels,
		Fields:                  session.Fields,
		RunbookURL:              session.RunbookURL,
		SlackMessageFingerprint: session.SlackMessageFingerprint,
		MCPSelection:            session.McpSelection,
		CreatedAt:               session.CreatedAt,
		StartedAt:               session.StartedAt,
		CompletedAt:             session.CompletedAt,
		DurationMs:              durationMs,
		ChatEnabled:             chatEnabled,
		ChatID:                  chatID,
		ChatMessageCount:        chatMessageCount,
		TotalStages:             totalStages,
		CompletedStages:         completedStages,
		FailedStages:            failedStages,
		HasParallelStages:       hasParallel,
		HasActionStages:         hasActionStages,
		ActionsExecuted:         actionsExecuted,
		InputTokens:             llmStats.InputTokens,
		OutputTokens:            llmStats.OutputTokens,
		TotalTokens:             llmStats.TotalTokens,
		ThinkingTokens:          llmStats.ThinkingTokens,
		CacheReadTokens:         llmStats.CacheReadTokens,
		CacheCreationTokens:     llmStats.CacheCreationTokens,
		CostEstimationEnabled:   s.costEstimationEnabled,
		LLMInteractionCount:     llmStats.Count,
		MCPInteractionCount:     mcpCount,
		CurrentStageIndex:       session.CurrentStageIndex,
		CurrentStageID:          session.CurrentStageID,
		LatestScore:             latestScore,
		ScoringStatus:           scoringStatus,
		ScoreID:                 scoreID,
		PostInvestigationSkips:  postInvestigationSkips(session.PostInvestigationSkips),
		ReviewStatus:            ptrStringFromReviewStatus(session.ReviewStatus),
		Assignee:                session.Assignee,
		QualityRating:           ptrStringFromQualityRating(session.QualityRating),
		ActionTaken:             session.ActionTaken,
		InvestigationFeedback:   session.InvestigationFeedback,
		FeedbackEdited:          feedbackEdited,
		FeedbackEditedBy:        feedbackEditedBy,
		FeedbackEditedAt:        feedbackEditedAt,
		Stages:                  stages,
	}
	if s.costEstimationEnabled {
		applySessionCostFields(resp, llmStats)
	}
	return resp, nil
}

// postInvestigationSkips copies gate-miss notes onto the session detail DTO.
// A nil or empty column stays absent from the JSON.
func postInvestigationSkips(in []schema.PostInvestigationSkip) []models.PostInvestigationSkip {
	if len(in) == 0 {
		return nil
	}
	out := make([]models.PostInvestigationSkip, len(in))
	for i, skip := range in {
		out[i] = models.PostInvestigationSkip{Name: skip.Name, Detail: skip.Detail}
	}
	return out
}

// GetSessionSummary returns lightweight statistics for a session.
func (s *SessionService) GetSessionSummary(ctx context.Context, sessionID string) (*models.SessionSummaryResponse, error) {
	session, err := s.client.AlertSession.Query().
		Where(alertsession.IDEQ(sessionID), alertsession.DeletedAtIsNil()).
		WithStages().
		WithSessionScores(func(q *ent.SessionScoreQuery) {
			q.Order(sessionscore.ByStartedAt(sql.OrderDesc()))
		}).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	llmStats, err := s.aggregateLLMStats(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	mcpCount, err := s.countMCPInteractions(ctx, sessionID)
	if err != nil {
		return nil, err
	}

	totalStages := len(session.Edges.Stages)
	completedStages := 0
	failedStages := 0
	for _, stg := range session.Edges.Stages {
		if stg.Status == stage.StatusCompleted {
			completedStages++
		}
		if stg.Status == stage.StatusFailed {
			failedStages++
		}
	}

	var durationMs *int64
	if session.StartedAt != nil && session.CompletedAt != nil {
		ms := session.CompletedAt.Sub(*session.StartedAt).Milliseconds()
		durationMs = &ms
	}

	resp := &models.SessionSummaryResponse{
		SessionID:             sessionID,
		TotalInteractions:     llmStats.Count + mcpCount,
		LLMInteractions:       llmStats.Count,
		MCPInteractions:       mcpCount,
		InputTokens:           llmStats.InputTokens,
		OutputTokens:          llmStats.OutputTokens,
		TotalTokens:           llmStats.TotalTokens,
		CostEstimationEnabled: s.costEstimationEnabled,
		TotalDurationMs:       durationMs,
		ChainStatistics: models.ChainStatistics{
			TotalStages:       totalStages,
			CompletedStages:   completedStages,
			FailedStages:      failedStages,
			CurrentStageIndex: session.CurrentStageIndex,
		},
	}
	if s.costEstimationEnabled {
		cost := llmStats.CostUsd
		resp.EstimatedCostUsd = &cost
		resp.CostCompleteness = models.DeriveCostCompleteness(llmStats.TokenBearing, llmStats.Priced)
		unpriced := llmStats.TokenBearing - llmStats.Priced
		resp.UnpricedInteractionCount = &unpriced
	}

	if scores := session.Edges.SessionScores; len(scores) > 0 {
		status := string(scores[0].Status)
		resp.ScoringStatus = &status
		for _, sc := range scores {
			if sc.Status == sessionscore.StatusCompleted && sc.TotalScore != nil {
				resp.TotalScore = sc.TotalScore
				break
			}
		}
	}

	return resp, nil
}

// GetSessionStatus returns the minimal polling-friendly status for a session.
// Single PK lookup, no edge-loading, no aggregate queries.
func (s *SessionService) GetSessionStatus(ctx context.Context, sessionID string) (*models.SessionStatusResponse, error) {
	session, err := s.client.AlertSession.Query().
		Where(
			alertsession.IDEQ(sessionID),
			alertsession.DeletedAtIsNil(),
		).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get session status: %w", err)
	}

	return &models.SessionStatusResponse{
		ID:                    session.ID,
		Status:                string(session.Status),
		FinalAnalysis:         session.FinalAnalysis,
		ExecutiveSummary:      session.ExecutiveSummary,
		ErrorMessage:          session.ErrorMessage,
		CancelledBy:           session.CancelledBy,
		CancelReason:          session.CancelReason,
		Labels:                session.Labels,
		Fields:                session.Fields,
		ReviewStatus:          ptrStringFromReviewStatus(session.ReviewStatus),
		Assignee:              session.Assignee,
		QualityRating:         ptrStringFromQualityRating(session.QualityRating),
		ActionTaken:           session.ActionTaken,
		InvestigationFeedback: session.InvestigationFeedback,
	}, nil
}

// GetActiveSessions returns in-progress + pending sessions.
func (s *SessionService) GetActiveSessions(ctx context.Context) (*models.ActiveSessionsResponse, error) {
	// Active sessions (in_progress or cancelling).
	activeSessions, err := s.client.AlertSession.Query().
		Where(
			alertsession.DeletedAtIsNil(),
			alertsession.StatusIn(alertsession.StatusInProgress, alertsession.StatusCancelling),
		).
		Order(ent.Asc(alertsession.FieldStartedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query active sessions: %w", err)
	}

	// Queued sessions (pending).
	queuedSessions, err := s.client.AlertSession.Query().
		Where(
			alertsession.DeletedAtIsNil(),
			alertsession.StatusEQ(alertsession.StatusPending),
		).
		Order(ent.Asc(alertsession.FieldCreatedAt)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query queued sessions: %w", err)
	}

	active := make([]models.ActiveSessionItem, 0, len(activeSessions))
	for _, sess := range activeSessions {
		var alertType *string
		if sess.AlertType != "" {
			alertType = &sess.AlertType
		}

		active = append(active, models.ActiveSessionItem{
			ID:                sess.ID,
			AlertType:         alertType,
			ChainID:           sess.ChainID,
			Status:            string(sess.Status),
			Author:            sess.Author,
			CreatedAt:         sess.CreatedAt,
			StartedAt:         sess.StartedAt,
			CurrentStageIndex: sess.CurrentStageIndex,
			CurrentStageID:    sess.CurrentStageID,
		})
	}

	queued := make([]models.QueuedSessionItem, 0, len(queuedSessions))
	for i, sess := range queuedSessions {
		var alertType *string
		if sess.AlertType != "" {
			alertType = &sess.AlertType
		}

		queued = append(queued, models.QueuedSessionItem{
			ID:            sess.ID,
			AlertType:     alertType,
			ChainID:       sess.ChainID,
			Status:        string(sess.Status),
			Author:        sess.Author,
			CreatedAt:     sess.CreatedAt,
			QueuePosition: i + 1,
		})
	}

	return &models.ActiveSessionsResponse{
		Active: active,
		Queued: queued,
	}, nil
}

// dashboardRow is the scan target for the single-query dashboard list.
// Uses explicit sql tags for column mapping since Scan doesn't support entity embedding.
type dashboardRow struct {
	// Entity fields.
	ID                string     `sql:"session_id"`
	AlertType         *string    `sql:"alert_type"` // nullable in DB
	ChainID           string     `sql:"chain_id"`
	Status            string     `sql:"status"`
	Author            *string    `sql:"author"`
	CancelledBy       *string    `sql:"cancelled_by"`
	CancelReason      *string    `sql:"cancel_reason"`
	CreatedAt         time.Time  `sql:"created_at"`
	StartedAt         *time.Time `sql:"started_at"`
	CompletedAt       *time.Time `sql:"completed_at"`
	ErrorMessage      *string    `sql:"error_message"`
	ExecutiveSummary  *string    `sql:"executive_summary"`
	Labels            []byte     `sql:"labels"`
	CurrentStageIndex *int       `sql:"current_stage_index"`
	CurrentStageID    *string    `sql:"current_stage_id"`
	// Aggregated columns from subqueries.
	// One jsonb object so input, output, total, cache, thinking, and cost
	// are summed in a single index pass per listed session.
	LLMTokenSums                []byte     `sql:"llm_token_sums"`
	MCPCount                    int        `sql:"mcp_count"`
	TotalStages                 int        `sql:"total_stages"`
	CompletedStages             int        `sql:"completed_stages"`
	HasParallel                 int        `sql:"has_parallel"`      // 0/1, mapped to bool on output
	HasSubAgents                int        `sql:"has_sub_agents"`    // 0/1, mapped to bool on output
	HasActionStages             int        `sql:"has_action_stages"` // 0/1, mapped to bool on output
	ActionsExecuted             *bool      `sql:"actions_executed"`
	HasPostInvestigation        int        `sql:"has_post_investigation"`         // 0/1, mapped to bool on output
	PostInvestigationActed      int        `sql:"post_investigation_acted"`       // 0/1, mapped to bool on output
	PostInvestigationInProgress int        `sql:"post_investigation_in_progress"` // 0/1, mapped to bool on output
	PostInvestigationMemos      *string    `sql:"post_investigation_memos"`
	ChatMsgCount                int        `sql:"chat_msg_count"`
	FallbackCount               int        `sql:"fallback_count"`
	MatchedInContent            int        `sql:"matched_in_content"` // 0/1, mapped to bool on output
	LatestScore                 *int       `sql:"latest_score"`
	ScoringStatus               *string    `sql:"scoring_status"`
	ReviewStatus                *string    `sql:"review_status"`
	Assignee                    *string    `sql:"assignee"`
	QualityRating               *string    `sql:"quality_rating"`
	ActionTaken                 *string    `sql:"action_taken"`
	InvestigationFeedback       *string    `sql:"investigation_feedback"`
	FeedbackEdited              int        `sql:"feedback_edited"`
	FeedbackEditedBy            *string    `sql:"feedback_edited_by"`
	FeedbackEditedAt            *time.Time `sql:"feedback_edited_at"`
}

// unmarshalLabels maps scanned jsonb into the session labels DTO.
// SQL NULL / JSON null → nil; "[]" → empty non-nil slice.
func unmarshalLabels(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var labels []string
	if err := json.Unmarshal(data, &labels); err != nil {
		return nil
	}
	return labels
}

// llmListTokenSums is the single per-session aggregate returned by the dashboard list.
type llmListTokenSums struct {
	Count         int     `json:"count"`
	Input         int64   `json:"input"`
	Output        int64   `json:"output"`
	Total         int64   `json:"total"`
	Thinking      int64   `json:"thinking"`
	CacheRead     int64   `json:"cache_read"`
	CacheCreation int64   `json:"cache_creation"`
	Cost          float64 `json:"cost"`
	TokenBearing  int     `json:"token_bearing"`
	Priced        int     `json:"priced"`
}

// llmListTokenAggregateSQL sums every token column for one session in one pass.
// sessionIDExpr is a quoted alert_sessions.id reference.
func llmListTokenAggregateSQL(sessionIDExpr string) string {
	return fmt.Sprintf(`(SELECT jsonb_build_object(
		'count', COUNT(*),
		'input', COALESCE(SUM(input_tokens), 0),
		'output', COALESCE(SUM(output_tokens), 0),
		'total', COALESCE(SUM(total_tokens), 0),
		'thinking', COALESCE(SUM(thinking_tokens), 0),
		'cache_read', COALESCE(SUM(cache_read_tokens), 0),
		'cache_creation', COALESCE(SUM(cache_creation_tokens), 0),
		'cost', COALESCE(SUM(estimated_cost_usd), 0),
		'token_bearing', COUNT(*) FILTER (WHERE %s),
		'priced', COUNT(*) FILTER (WHERE %s AND estimated_cost_usd IS NOT NULL)
	) FROM llm_interactions WHERE session_id = %s)`, tokenBearingPredicateSQL, tokenBearingPredicateSQL, sessionIDExpr)
}

func parseLLMListTokenSums(raw []byte) (llmListTokenSums, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return llmListTokenSums{}, nil
	}
	var sums llmListTokenSums
	if err := json.Unmarshal(raw, &sums); err != nil {
		return llmListTokenSums{}, fmt.Errorf("failed to parse session list token sums: %w", err)
	}
	return sums, nil
}

// postInvestigationExistsSQL returns an EXISTS clause over the session's
// post-investigation stages. actedOnly limits it to stages that acted.
func postInvestigationExistsSQL(sid string, actedOnly bool) string {
	cond := ""
	if actedOnly {
		cond = " AND actions_executed = true"
	}
	return fmt.Sprintf("EXISTS(SELECT 1 FROM stages WHERE session_id = %s AND stage_type = '%s'%s)",
		sid, stage.StageTypePostInvestigation, cond)
}

// postInvestigationInProgressSQL returns an EXISTS clause over the session's
// post-investigation stages that have not reached a terminal status yet.
func postInvestigationInProgressSQL(sid string) string {
	return fmt.Sprintf("EXISTS(SELECT 1 FROM stages WHERE session_id = %s AND stage_type = '%s' AND status IN ('pending', 'active'))",
		sid, stage.StageTypePostInvestigation)
}

// appendPostInvestigationSelects adds the has_post_investigation,
// post_investigation_acted and post_investigation_in_progress 0/1 columns,
// plus the concatenated memos used to extract post_investigation_links, for
// session list rows.
func appendPostInvestigationSelects(sel *sql.Selector, sid string) {
	sel.AppendSelectAs(
		fmt.Sprintf("(CASE WHEN %s THEN 1 ELSE 0 END)", postInvestigationExistsSQL(sid, false)),
		"has_post_investigation",
	)
	sel.AppendSelectAs(
		fmt.Sprintf("(CASE WHEN %s THEN 1 ELSE 0 END)", postInvestigationExistsSQL(sid, true)),
		"post_investigation_acted",
	)
	sel.AppendSelectAs(
		fmt.Sprintf("(CASE WHEN %s THEN 1 ELSE 0 END)", postInvestigationInProgressSQL(sid)),
		"post_investigation_in_progress",
	)
	sel.AppendSelectAs(postInvestigationMemosSQL(sid), "post_investigation_memos")
}

// postInvestigationMemosSQL returns the latest top-level final_analysis memo
// for each post-investigation stage, concatenated in stage_index order.
// NULL when the session has no post-investigation stage. The stage primary
// key is stages.stage_id.
func postInvestigationMemosSQL(sid string) string {
	return fmt.Sprintf(`(CASE WHEN %s THEN (
		SELECT string_agg(memo, E'\n' ORDER BY stage_index)
		FROM (
			SELECT DISTINCT ON (s.stage_id) s.stage_index, te.content AS memo
			FROM stages s
			JOIN timeline_events te ON te.stage_id = s.stage_id
			WHERE s.session_id = %s
				AND s.stage_type = '%s'
				AND te.event_type = '%s'
				AND te.parent_execution_id IS NULL
			ORDER BY s.stage_id, te.sequence_number DESC
		) latest
	) ELSE NULL END)`,
		postInvestigationExistsSQL(sid, false),
		sid,
		stage.StageTypePostInvestigation,
		timelineevent.EventTypeFinalAnalysis,
	)
}

// applyDashboardLabelFilter adds the label / label_scope predicate.
// An empty scope keeps the historical label= contains filter.
func applyDashboardLabelFilter(query *ent.AlertSessionQuery, params models.DashboardListParams) (*ent.AlertSessionQuery, error) {
	switch params.LabelScope {
	case models.LabelScopeAny:
		return query.Where(func(sel *sql.Selector) {
			sel.Where(labelAnyPredicate(sel))
		}), nil
	case models.LabelScopeNone:
		return query.Where(func(sel *sql.Selector) {
			sel.Where(labelNonePredicate(sel))
		}), nil
	case models.LabelScopeNamesOrNone, "":
		if params.Label == "" {
			return query, nil
		}
		payloads, err := labelContainsPayloads(params.Label)
		if err != nil {
			return nil, err
		}
		includeNone := params.LabelScope == models.LabelScopeNamesOrNone
		return query.Where(func(sel *sql.Selector) {
			t := sel.TableName()
			preds := make([]*sql.Predicate, 0, len(payloads)+1)
			for _, payload := range payloads {
				p := payload
				preds = append(preds, sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf("%q.%q @> ", t, alertsession.FieldLabels))
					b.Arg(p)
					b.WriteString("::jsonb")
				}))
			}
			if includeNone {
				preds = append(preds, labelNonePredicate(sel))
			}
			sel.Where(sql.Or(preds...))
		}), nil
	default:
		return nil, fmt.Errorf("invalid label_scope %q", params.LabelScope)
	}
}

func labelContainsPayloads(label string) ([]string, error) {
	payloads := make([]string, 0)
	for name := range strings.SplitSeq(label, ",") {
		payload, err := json.Marshal([]string{name})
		if err != nil {
			return nil, fmt.Errorf("marshal label filter: %w", err)
		}
		payloads = append(payloads, string(payload))
	}
	return payloads, nil
}

func labelsColumn(sel *sql.Selector) string {
	return fmt.Sprintf("%q.%q", sel.TableName(), alertsession.FieldLabels)
}

// labelNonePredicate matches SQL NULL, JSON null, a non-array, or an empty array.
// jsonb_array_length errors on non-arrays, so the length check stays inside CASE.
func labelNonePredicate(sel *sql.Selector) *sql.Predicate {
	col := labelsColumn(sel)
	return sql.P(func(b *sql.Builder) {
		b.WriteString(fmt.Sprintf(
			"(%s IS NULL OR CASE WHEN jsonb_typeof(%s) = 'array' THEN jsonb_array_length(%s) = 0 ELSE TRUE END)",
			col, col, col,
		))
	})
}

// labelAnyPredicate matches a labels array with at least one element.
func labelAnyPredicate(sel *sql.Selector) *sql.Predicate {
	col := labelsColumn(sel)
	return sql.P(func(b *sql.Builder) {
		b.WriteString(fmt.Sprintf(
			"(CASE WHEN jsonb_typeof(%s) = 'array' THEN jsonb_array_length(%s) > 0 ELSE FALSE END)",
			col, col,
		))
	})
}

// ListSessionsForDashboard returns a paginated, filtered session list with aggregated stats.
// All aggregated statistics are computed via SQL subqueries in a single query to avoid N+1.
func (s *SessionService) ListSessionsForDashboard(ctx context.Context, params models.DashboardListParams) (*models.DashboardListResponse, error) {
	query := s.client.AlertSession.Query().Where(alertsession.DeletedAtIsNil())

	// Apply filters.
	if params.Status != "" {
		statuses := strings.Split(params.Status, ",")
		entStatuses := make([]alertsession.Status, 0, len(statuses))
		for _, st := range statuses {
			entStatuses = append(entStatuses, alertsession.Status(st))
		}
		query = query.Where(alertsession.StatusIn(entStatuses...))
	}
	if params.AlertType != "" {
		query = query.Where(alertsession.AlertTypeEQ(params.AlertType))
	}
	if params.ChainID != "" {
		query = query.Where(alertsession.ChainIDEQ(params.ChainID))
	}
	if params.Search != "" {
		search := params.Search
		query = query.Where(func(sel *sql.Selector) {
			t := sel.TableName()
			sel.Where(sql.Or(
				sql.ContainsFold(alertsession.FieldAlertData, search),
				sql.ContainsFold(alertsession.FieldFinalAnalysis, search),
				sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf(
						`EXISTS (SELECT 1 FROM timeline_events te WHERE te.session_id = %q.%q AND to_tsvector('english', te.content) @@ plainto_tsquery('english', `,
						t, alertsession.FieldID,
					))
					b.Arg(search)
					b.WriteString("))")
				}),
			))
		})
	}
	if params.StartDate != nil {
		query = query.Where(alertsession.CreatedAtGTE(*params.StartDate))
	}
	if params.EndDate != nil {
		query = query.Where(alertsession.CreatedAtLT(*params.EndDate))
	}
	if params.ScoringStatus != "" {
		query = query.Where(func(sel *sql.Selector) {
			t := sel.TableName()
			sid := fmt.Sprintf("%q.%q", t, alertsession.FieldID)
			// Use the latest row per session for mutually exclusive buckets.
			latestStatus := fmt.Sprintf(
				"(SELECT status FROM session_scores WHERE session_id = %s ORDER BY started_at DESC LIMIT 1)", sid)
			switch params.ScoringStatus {
			case "scored":
				sel.Where(sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf("%s = 'completed'", latestStatus))
				}))
			case "not_scored":
				sel.Where(sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf(
						"NOT EXISTS (SELECT 1 FROM session_scores WHERE session_id = %s)", sid))
				}))
			case "scoring_in_progress":
				sel.Where(sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf("%s IN ('pending','in_progress')", latestStatus))
				}))
			case "scoring_failed":
				sel.Where(sql.P(func(b *sql.Builder) {
					b.WriteString(fmt.Sprintf("%s IN ('failed','timed_out','cancelled')", latestStatus))
				}))
			}
		})
	}
	if params.PostInvestigation != "" {
		query = query.Where(func(sel *sql.Selector) {
			sid := fmt.Sprintf("%q.%q", sel.TableName(), alertsession.FieldID)
			var cond string
			switch params.PostInvestigation {
			case models.PostInvestigationActed:
				cond = postInvestigationExistsSQL(sid, true)
			case models.PostInvestigationRan:
				cond = postInvestigationExistsSQL(sid, false)
			case models.PostInvestigationNone:
				cond = "NOT " + postInvestigationExistsSQL(sid, false)
			default:
				return
			}
			sel.Where(sql.P(func(b *sql.Builder) { b.WriteString(cond) }))
		})
	}
	if params.ReviewStatus != "" {
		statuses := strings.Split(params.ReviewStatus, ",")
		reviewStatuses := make([]alertsession.ReviewStatus, 0, len(statuses))
		for _, rs := range statuses {
			reviewStatuses = append(reviewStatuses, alertsession.ReviewStatus(rs))
		}
		query = query.Where(alertsession.ReviewStatusIn(reviewStatuses...))
	}
	if params.Assignee != "" {
		query = query.Where(alertsession.AssigneeEQ(params.Assignee))
	}
	if params.QualityRating != "" {
		query = query.Where(alertsession.QualityRatingEQ(alertsession.QualityRating(params.QualityRating)))
	}
	query, err := applyDashboardLabelFilter(query, params)
	if err != nil {
		return nil, err
	}

	// Count total (before pagination).
	totalCount, err := query.Clone().Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to count sessions: %w", err)
	}

	// Apply sorting. Duration, score, and completed_at use ORDER BY expressions
	// (completed_at needs NULLS LAST). The others use Ent helpers.
	isComputedSort := params.SortBy == "duration" || params.SortBy == "score" || params.SortBy == "completed_at"
	if !isComputedSort {
		orderFunc := ent.Desc(alertsession.FieldCreatedAt)
		switch params.SortBy {
		case "created_at":
			if params.SortOrder == "asc" {
				orderFunc = ent.Asc(alertsession.FieldCreatedAt)
			} else {
				orderFunc = ent.Desc(alertsession.FieldCreatedAt)
			}
		case "status":
			if params.SortOrder == "asc" {
				orderFunc = ent.Asc(alertsession.FieldStatus)
			} else {
				orderFunc = ent.Desc(alertsession.FieldStatus)
			}
		case "alert_type":
			if params.SortOrder == "asc" {
				orderFunc = ent.Asc(alertsession.FieldAlertType)
			} else {
				orderFunc = ent.Desc(alertsession.FieldAlertType)
			}
		case "author":
			if params.SortOrder == "asc" {
				orderFunc = ent.Asc(alertsession.FieldAuthor)
			} else {
				orderFunc = ent.Desc(alertsession.FieldAuthor)
			}
		case "quality_rating":
			if params.SortOrder == "asc" {
				orderFunc = ent.Asc(alertsession.FieldQualityRating)
			} else {
				orderFunc = ent.Desc(alertsession.FieldQualityRating)
			}
		}
		query = query.Order(orderFunc)
	}

	// Clamp pagination params to safe values (defensive against zero/negative).
	pageSize := params.PageSize
	if pageSize < 1 {
		pageSize = 25
	}
	page := params.Page
	if page < 1 {
		page = 1
	}

	// Paginate.
	offset := (page - 1) * pageSize

	// Scan with aggregate subqueries in a single query.
	var rows []dashboardRow
	err = query.
		Limit(pageSize).
		Offset(offset).
		Modify(func(sel *sql.Selector) {
			t := sel.TableName()
			sid := fmt.Sprintf("%q.%q", t, alertsession.FieldID)

			// Explicitly select only the entity columns we need (avoids unmapped column errors).
			sel.Select(
				sel.C(alertsession.FieldID),
				sel.C(alertsession.FieldAlertType),
				sel.C(alertsession.FieldChainID),
				sel.C(alertsession.FieldStatus),
				sel.C(alertsession.FieldAuthor),
				sel.C(alertsession.FieldCancelledBy),
				sel.C(alertsession.FieldCancelReason),
				sel.C(alertsession.FieldCreatedAt),
				sel.C(alertsession.FieldStartedAt),
				sel.C(alertsession.FieldCompletedAt),
				sel.C(alertsession.FieldErrorMessage),
				sel.C(alertsession.FieldExecutiveSummary),
				sel.C(alertsession.FieldLabels),
				sel.C(alertsession.FieldCurrentStageIndex),
				sel.C(alertsession.FieldCurrentStageID),
				sel.C(alertsession.FieldReviewStatus),
				sel.C(alertsession.FieldAssignee),
				sel.C(alertsession.FieldQualityRating),
				sel.C(alertsession.FieldActionTaken),
				sel.C(alertsession.FieldInvestigationFeedback),
			)

			// One aggregate per listed session. Target-list subqueries run for the
			// page only, and folding every token column into that pass avoids
			// a separate index scan per sum.
			sel.AppendSelectAs(llmListTokenAggregateSQL(sid), "llm_token_sums")

			// MCP interaction count.
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT COUNT(*) FROM mcp_interactions WHERE session_id = %s)", sid),
				"mcp_count",
			)

			// Stage aggregates.
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT COUNT(*) FROM stages WHERE session_id = %s)", sid),
				"total_stages",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT COUNT(*) FROM stages WHERE session_id = %s AND status = 'completed')", sid),
				"completed_stages",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(CASE WHEN EXISTS(SELECT 1 FROM stages WHERE session_id = %s AND parallel_type IS NOT NULL) THEN 1 ELSE 0 END)", sid),
				"has_parallel",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(CASE WHEN EXISTS(SELECT 1 FROM agent_executions WHERE session_id = %s AND parent_execution_id IS NOT NULL) THEN 1 ELSE 0 END)", sid),
				"has_sub_agents",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(CASE WHEN EXISTS(SELECT 1 FROM stages WHERE session_id = %s AND stage_type = '%s' AND actions_executed IS NOT NULL) THEN 1 ELSE 0 END)", sid, stage.StageTypeAction),
				"has_action_stages",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT bool_or(actions_executed) FROM stages WHERE session_id = %s AND stage_type = '%s' AND actions_executed IS NOT NULL)", sid, stage.StageTypeAction),
				"actions_executed",
			)
			appendPostInvestigationSelects(sel, sid)

			// Chat message count (chat_user_messages → chats → session).
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT COUNT(*) FROM chat_user_messages WHERE chat_id IN (SELECT chat_id FROM chats WHERE session_id = %s))", sid),
				"chat_msg_count",
			)

			// Provider fallback count.
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT COUNT(*) FROM timeline_events WHERE session_id = %s AND event_type = 'provider_fallback')", sid),
				"fallback_count",
			)

			// Whether the search matched in timeline event content (vs. session-level fields).
			if params.Search != "" {
				sel.AppendSelectExprAs(
					sql.P(func(b *sql.Builder) {
						b.WriteString(fmt.Sprintf(
							"(CASE WHEN EXISTS(SELECT 1 FROM timeline_events te WHERE te.session_id = %s AND to_tsvector('english', te.content) @@ plainto_tsquery('english', ",
							sid,
						))
						b.Arg(params.Search)
						b.WriteString(")) THEN 1 ELSE 0 END)")
					}),
					"matched_in_content",
				)
			} else {
				sel.AppendSelectExprAs(sql.Expr("0"), "matched_in_content")
			}

			// Scoring subqueries: latest completed score and current scoring status.
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT total_score FROM session_scores WHERE session_id = %s AND status = 'completed' ORDER BY started_at DESC LIMIT 1)", sid),
				"latest_score",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT status FROM session_scores WHERE session_id = %s ORDER BY started_at DESC LIMIT 1)", sid),
				"scoring_status",
			)

			sel.AppendSelectAs(
				fmt.Sprintf("(CASE WHEN EXISTS(SELECT 1 FROM session_review_activities WHERE session_id = %s AND action = 'update_feedback') THEN 1 ELSE 0 END)", sid),
				"feedback_edited",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT actor FROM session_review_activities WHERE session_id = %s AND action = 'update_feedback' ORDER BY created_at DESC LIMIT 1)", sid),
				"feedback_edited_by",
			)
			sel.AppendSelectAs(
				fmt.Sprintf("(SELECT created_at FROM session_review_activities WHERE session_id = %s AND action = 'update_feedback' ORDER BY created_at DESC LIMIT 1)", sid),
				"feedback_edited_at",
			)

			// Computed sort expressions applied inside Modify since they reference subquery results.
			dir := "DESC"
			if params.SortOrder == "asc" {
				dir = "ASC"
			}
			switch params.SortBy {
			case "completed_at":
				sel.OrderExpr(sql.Expr(fmt.Sprintf("completed_at %s NULLS LAST", dir)))
			case "duration":
				sel.OrderExpr(sql.Expr(fmt.Sprintf("(completed_at - started_at) %s NULLS LAST", dir)))
			case "score":
				sel.OrderExpr(sql.Expr(fmt.Sprintf(
					"(SELECT total_score FROM session_scores WHERE session_id = %s AND status = 'completed' ORDER BY started_at DESC LIMIT 1) %s NULLS LAST",
					sid, dir)))
			}
		}).
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to list sessions: %w", err)
	}

	// Build response items from scanned rows.
	items := make([]models.DashboardSessionItem, 0, len(rows))
	for _, row := range rows {
		llmSums, err := parseLLMListTokenSums(row.LLMTokenSums)
		if err != nil {
			return nil, err
		}
		var durationMs *int64
		if row.StartedAt != nil && row.CompletedAt != nil {
			ms := row.CompletedAt.Sub(*row.StartedAt).Milliseconds()
			durationMs = &ms
		}

		item := models.DashboardSessionItem{
			ID:                          row.ID,
			AlertType:                   row.AlertType,
			ChainID:                     row.ChainID,
			Status:                      row.Status,
			Author:                      row.Author,
			CancelledBy:                 row.CancelledBy,
			CancelReason:                row.CancelReason,
			CreatedAt:                   row.CreatedAt,
			StartedAt:                   row.StartedAt,
			CompletedAt:                 row.CompletedAt,
			DurationMs:                  durationMs,
			ErrorMessage:                row.ErrorMessage,
			ExecutiveSummary:            row.ExecutiveSummary,
			Labels:                      unmarshalLabels(row.Labels),
			LLMInteractionCount:         llmSums.Count,
			MCPInteractionCount:         row.MCPCount,
			InputTokens:                 llmSums.Input,
			OutputTokens:                llmSums.Output,
			TotalTokens:                 llmSums.Total,
			ThinkingTokens:              llmSums.Thinking,
			CacheReadTokens:             llmSums.CacheRead,
			CacheCreationTokens:         llmSums.CacheCreation,
			TotalStages:                 row.TotalStages,
			CompletedStages:             row.CompletedStages,
			HasParallelStages:           row.HasParallel != 0,
			HasSubAgents:                row.HasSubAgents != 0,
			HasActionStages:             row.HasActionStages != 0,
			ActionsExecuted:             row.ActionsExecuted,
			HasPostInvestigation:        row.HasPostInvestigation != 0,
			PostInvestigationActed:      row.PostInvestigationActed != 0,
			PostInvestigationInProgress: row.PostInvestigationInProgress != 0,
			PostInvestigationLinks:      postInvestigationLinks(row.PostInvestigationMemos),
			ChatMessageCount:            row.ChatMsgCount,
			ProviderFallbackCount:       row.FallbackCount,
			CurrentStageIndex:           row.CurrentStageIndex,
			CurrentStageID:              row.CurrentStageID,
			MatchedInContent:            row.MatchedInContent != 0,
			LatestScore:                 row.LatestScore,
			ScoringStatus:               row.ScoringStatus,
			ReviewStatus:                row.ReviewStatus,
			Assignee:                    row.Assignee,
			QualityRating:               row.QualityRating,
			ActionTaken:                 row.ActionTaken,
			InvestigationFeedback:       row.InvestigationFeedback,
			FeedbackEdited:              row.FeedbackEdited != 0,
			FeedbackEditedBy:            row.FeedbackEditedBy,
			FeedbackEditedAt:            row.FeedbackEditedAt,
		}
		if s.costEstimationEnabled {
			cost := llmSums.Cost
			item.EstimatedCostUsd = &cost
			item.CostCompleteness = models.DeriveCostCompleteness(llmSums.TokenBearing, llmSums.Priced)
		}
		items = append(items, item)
	}

	totalPages := 0
	if totalCount > 0 {
		totalPages = (totalCount + pageSize - 1) / pageSize
	}

	return &models.DashboardListResponse{
		Sessions:              items,
		CostEstimationEnabled: s.costEstimationEnabled,
		Pagination: models.PaginationInfo{
			Page:       page,
			PageSize:   pageSize,
			TotalPages: totalPages,
			TotalItems: totalCount,
		},
	}, nil
}

// --- Aggregate helpers ---

// tokenBearingPredicateSQL matches LLM rows that contribute to cost completeness.
const tokenBearingPredicateSQL = `(COALESCE(input_tokens, 0) > 0 OR COALESCE(output_tokens, 0) > 0 OR COALESCE(thinking_tokens, 0) > 0 OR COALESCE(cache_read_tokens, 0) > 0 OR COALESCE(cache_creation_tokens, 0) > 0)`

// llmSessionStats holds session-level LLM interaction aggregates.
type llmSessionStats struct {
	Count               int
	InputTokens         int64
	OutputTokens        int64
	TotalTokens         int64
	ThinkingTokens      int64
	CacheReadTokens     int64
	CacheCreationTokens int64
	CostUsd             float64
	TokenBearing        int
	Priced              int
}

// aggregateLLMStats returns LLM interaction count, token sums, and cost completeness counts.
func (s *SessionService) aggregateLLMStats(ctx context.Context, sessionID string) (llmSessionStats, error) {
	// SUM returns NULL when all values are NULL (nullable columns).
	var results []struct {
		Count          int                `json:"count"`
		InputSum       stdsql.NullInt64   `json:"input_sum"`
		OutputSum      stdsql.NullInt64   `json:"output_sum"`
		TotalSum       stdsql.NullInt64   `json:"total_sum"`
		ThinkingSum    stdsql.NullInt64   `json:"thinking_sum"`
		CacheReadSum   stdsql.NullInt64   `json:"cache_read_sum"`
		CacheCreateSum stdsql.NullInt64   `json:"cache_create_sum"`
		CostSum        stdsql.NullFloat64 `json:"cost_sum"`
		TokenBearing   int                `json:"token_bearing"`
		Priced         int                `json:"priced"`
	}

	err := s.client.LLMInteraction.Query().
		Where(llminteraction.SessionIDEQ(sessionID)).
		Aggregate(
			ent.As(ent.Count(), "count"),
			ent.As(ent.Sum(llminteraction.FieldInputTokens), "input_sum"),
			ent.As(ent.Sum(llminteraction.FieldOutputTokens), "output_sum"),
			ent.As(ent.Sum(llminteraction.FieldTotalTokens), "total_sum"),
			ent.As(ent.Sum(llminteraction.FieldThinkingTokens), "thinking_sum"),
			ent.As(ent.Sum(llminteraction.FieldCacheReadTokens), "cache_read_sum"),
			ent.As(ent.Sum(llminteraction.FieldCacheCreationTokens), "cache_create_sum"),
			ent.As(ent.Sum(llminteraction.FieldEstimatedCostUsd), "cost_sum"),
			ent.As(func(_ *sql.Selector) string {
				return "COUNT(*) FILTER (WHERE " + tokenBearingPredicateSQL + ")"
			}, "token_bearing"),
			ent.As(func(_ *sql.Selector) string {
				return "COUNT(*) FILTER (WHERE " + tokenBearingPredicateSQL + " AND estimated_cost_usd IS NOT NULL)"
			}, "priced"),
		).
		Scan(ctx, &results)
	if err != nil {
		return llmSessionStats{}, fmt.Errorf("failed to aggregate LLM stats: %w", err)
	}

	if len(results) == 0 {
		return llmSessionStats{}, nil
	}
	r := results[0]
	return llmSessionStats{
		Count:               r.Count,
		InputTokens:         r.InputSum.Int64,
		OutputTokens:        r.OutputSum.Int64,
		TotalTokens:         r.TotalSum.Int64,
		ThinkingTokens:      r.ThinkingSum.Int64,
		CacheReadTokens:     r.CacheReadSum.Int64,
		CacheCreationTokens: r.CacheCreateSum.Int64,
		CostUsd:             r.CostSum.Float64,
		TokenBearing:        r.TokenBearing,
		Priced:              r.Priced,
	}, nil
}

// executionUsageStats holds per-execution token and cost aggregates.
type executionUsageStats struct {
	Input        int64
	Output       int64
	Total        int64
	Cost         float64
	TokenBearing int
	Priced       int
}

// aggregateExecutionUsageStats returns per-execution token/cost sums for a session.
func (s *SessionService) aggregateExecutionUsageStats(ctx context.Context, sessionID string) (map[string]executionUsageStats, error) {
	var rows []struct {
		ExecutionID  stdsql.NullString  `json:"execution_id"`
		InputSum     stdsql.NullInt64   `json:"input_sum"`
		OutputSum    stdsql.NullInt64   `json:"output_sum"`
		TotalSum     stdsql.NullInt64   `json:"total_sum"`
		CostSum      stdsql.NullFloat64 `json:"cost_sum"`
		TokenBearing int                `json:"token_bearing"`
		Priced       int                `json:"priced"`
	}

	err := s.client.LLMInteraction.Query().
		Where(llminteraction.SessionIDEQ(sessionID)).
		GroupBy(llminteraction.FieldExecutionID).
		Aggregate(
			ent.As(ent.Sum(llminteraction.FieldInputTokens), "input_sum"),
			ent.As(ent.Sum(llminteraction.FieldOutputTokens), "output_sum"),
			ent.As(ent.Sum(llminteraction.FieldTotalTokens), "total_sum"),
			ent.As(ent.Sum(llminteraction.FieldEstimatedCostUsd), "cost_sum"),
			ent.As(func(_ *sql.Selector) string {
				return "COUNT(*) FILTER (WHERE " + tokenBearingPredicateSQL + ")"
			}, "token_bearing"),
			ent.As(func(_ *sql.Selector) string {
				return "COUNT(*) FILTER (WHERE " + tokenBearingPredicateSQL + " AND estimated_cost_usd IS NOT NULL)"
			}, "priced"),
		).
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate execution usage stats: %w", err)
	}

	result := make(map[string]executionUsageStats, len(rows))
	for _, row := range rows {
		if !row.ExecutionID.Valid {
			continue
		}
		result[row.ExecutionID.String] = executionUsageStats{
			Input:        row.InputSum.Int64,
			Output:       row.OutputSum.Int64,
			Total:        row.TotalSum.Int64,
			Cost:         row.CostSum.Float64,
			TokenBearing: row.TokenBearing,
			Priced:       row.Priced,
		}
	}
	return result, nil
}

func applySessionCostFields(resp *models.SessionDetailResponse, stats llmSessionStats) {
	cost := stats.CostUsd
	resp.EstimatedCostUsd = &cost
	resp.CostCompleteness = models.DeriveCostCompleteness(stats.TokenBearing, stats.Priced)
	unpriced := stats.TokenBearing - stats.Priced
	resp.UnpricedInteractionCount = &unpriced
}

func applyExecutionCostFields(overview *models.ExecutionOverview, stats executionUsageStats) {
	cost := stats.Cost
	overview.EstimatedCostUsd = &cost
	overview.CostCompleteness = models.DeriveCostCompleteness(stats.TokenBearing, stats.Priced)
	unpriced := stats.TokenBearing - stats.Priced
	overview.UnpricedInteractionCount = &unpriced
}

// countMCPInteractions returns the MCP interaction count for a session.
func (s *SessionService) countMCPInteractions(ctx context.Context, sessionID string) (int, error) {
	count, err := s.client.MCPInteraction.Query().
		Where(mcpinteraction.SessionIDEQ(sessionID)).
		Count(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to count MCP interactions: %w", err)
	}
	return count, nil
}

// GetDistinctAlertTypes returns distinct alert_type values from non-deleted sessions.
func (s *SessionService) GetDistinctAlertTypes(ctx context.Context) ([]string, error) {
	var results []string
	err := s.client.AlertSession.Query().
		Where(
			alertsession.DeletedAtIsNil(),
			alertsession.AlertTypeNotNil(),
		).
		Unique(true).
		Select(alertsession.FieldAlertType).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get distinct alert types: %w", err)
	}
	if results == nil {
		results = []string{}
	}
	return results, nil
}

// GetDistinctLabels returns distinct stored label tokens from non-deleted sessions.
// NULL and empty arrays are excluded. Names are sorted lexicographically.
func (s *SessionService) GetDistinctLabels(ctx context.Context) ([]string, error) {
	var results []string
	err := s.client.AlertSession.Query().
		Where(
			alertsession.DeletedAtIsNil(),
			alertsession.LabelsNotNil(),
		).
		Unique(false).
		Modify(func(sel *sql.Selector) {
			t := sel.TableName()
			col := fmt.Sprintf("%q.%q", t, alertsession.FieldLabels)
			sel.SelectExpr(sql.Expr("DISTINCT jsonb_array_elements_text(" + col + ")"))
			sel.Where(sql.P(func(b *sql.Builder) {
				b.WriteString("jsonb_typeof(" + col + ") = 'array' AND jsonb_array_length(" + col + ") > 0")
			}))
			sel.OrderExpr(sql.Expr("1"))
		}).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get distinct labels: %w", err)
	}
	if results == nil {
		results = []string{}
	}
	return results, nil
}

// GetDistinctChainIDs returns distinct chain_id values from non-deleted sessions.
func (s *SessionService) GetDistinctChainIDs(ctx context.Context) ([]string, error) {
	var results []string
	err := s.client.AlertSession.Query().
		Where(alertsession.DeletedAtIsNil()).
		Unique(true).
		Select(alertsession.FieldChainID).
		Scan(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to get distinct chain IDs: %w", err)
	}
	if results == nil {
		results = []string{}
	}
	return results, nil
}

// fallbackEventMeta holds parsed metadata from a provider_fallback timeline event.
type fallbackEventMeta struct {
	Reason    string
	ErrorCode string
	Attempt   int
}

// loadFallbackMetadata queries all provider_fallback timeline events for a session
// and returns a map keyed by execution_id.
func (s *SessionService) loadFallbackMetadata(ctx context.Context, sessionID string) (map[string]fallbackEventMeta, error) {
	events, err := s.client.TimelineEvent.Query().
		Where(
			timelineevent.SessionIDEQ(sessionID),
			timelineevent.EventTypeEQ(timelineevent.EventTypeProviderFallback),
		).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load fallback timeline events: %w", err)
	}

	result := make(map[string]fallbackEventMeta, len(events))
	for _, ev := range events {
		if ev.ExecutionID == nil {
			continue
		}
		execID := *ev.ExecutionID

		var meta fallbackEventMeta
		if ev.Metadata != nil {
			if r, ok := ev.Metadata["reason"].(string); ok {
				meta.Reason = r
			}
			if c, ok := ev.Metadata["error_code"].(string); ok {
				meta.ErrorCode = c
			}
			if a, ok := ev.Metadata["attempt"].(float64); ok {
				meta.Attempt = int(a)
			}
		}

		// Keep the latest attempt if multiple fallbacks occurred for the same execution
		if existing, exists := result[execID]; !exists || meta.Attempt > existing.Attempt {
			result[execID] = meta
		}
	}
	return result, nil
}

// buildExecutionOverview creates an ExecutionOverview from an AgentExecution entity.
func buildExecutionOverview(
	exec *ent.AgentExecution,
	execStats map[string]executionUsageStats,
	fallbackMeta map[string]fallbackEventMeta,
	costEstimationEnabled bool,
) models.ExecutionOverview {
	stats := execStats[exec.ID]
	var durationMs *int64
	if exec.DurationMs != nil {
		v := int64(*exec.DurationMs)
		durationMs = &v
	}
	overview := models.ExecutionOverview{
		ExecutionID:             exec.ID,
		AgentName:               exec.AgentName,
		AgentIndex:              exec.AgentIndex,
		Status:                  string(exec.Status),
		LLMBackend:              exec.LlmBackend,
		LLMProvider:             exec.LlmProvider,
		ModelName:               exec.ModelName,
		ReasoningEffort:         exec.ReasoningEffort,
		StartedAt:               exec.StartedAt,
		CompletedAt:             exec.CompletedAt,
		DurationMs:              durationMs,
		ErrorMessage:            exec.ErrorMessage,
		InputTokens:             stats.Input,
		OutputTokens:            stats.Output,
		TotalTokens:             stats.Total,
		ParentExecutionID:       exec.ParentExecutionID,
		Task:                    exec.Task,
		OriginalLLMProvider:     exec.OriginalLlmProvider,
		OriginalLLMBackend:      exec.OriginalLlmBackend,
		OriginalModelName:       exec.OriginalModelName,
		OriginalReasoningEffort: exec.OriginalReasoningEffort,
	}
	if costEstimationEnabled {
		applyExecutionCostFields(&overview, stats)
	}

	if fm, ok := fallbackMeta[exec.ID]; ok {
		if fm.Reason != "" {
			overview.FallbackReason = &fm.Reason
		}
		if fm.ErrorCode != "" {
			overview.FallbackErrorCode = &fm.ErrorCode
		}
		if fm.Attempt > 0 {
			overview.FallbackAttempt = &fm.Attempt
		}
	}

	return overview
}

func ptrStringFromReviewStatus(v *alertsession.ReviewStatus) *string {
	if v == nil {
		return nil
	}
	s := string(*v)
	return &s
}

func ptrStringFromQualityRating(v *alertsession.QualityRating) *string {
	if v == nil {
		return nil
	}
	s := string(*v)
	return &s
}

// validateMCPOverride validates MCP server selection override
func (s *SessionService) validateMCPOverride(mcp *models.MCPSelectionConfig) error {
	// Validate all MCP server names exist in registry
	for _, server := range mcp.Servers {
		if _, err := s.mcpServerRegistry.Get(server.Name); err != nil {
			return fmt.Errorf("MCP server '%s' not found: %w", server.Name, err)
		}
	}
	return nil
}
