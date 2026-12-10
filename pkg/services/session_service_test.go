package services

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent"
	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/ent/alertsession"
	"github.com/codeready-toolchain/tarsy/ent/llminteraction"
	"github.com/codeready-toolchain/tarsy/ent/mcpinteraction"
	"github.com/codeready-toolchain/tarsy/ent/sessionscore"
	"github.com/codeready-toolchain/tarsy/ent/stage"
	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/models"
	testdb "github.com/codeready-toolchain/tarsy/test/database"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewSessionService(t *testing.T) {
	client := testdb.NewTestClient(t)

	t.Run("panics when chainRegistry is nil", func(t *testing.T) {
		mcpRegistry := config.NewMCPServerRegistry(map[string]*config.MCPServerConfig{})
		assert.Panics(t, func() {
			NewSessionService(client.Client, nil, mcpRegistry)
		})
	})

	t.Run("panics when mcpServerRegistry is nil", func(t *testing.T) {
		chainRegistry := config.NewChainRegistry(map[string]*config.ChainConfig{})
		assert.Panics(t, func() {
			NewSessionService(client.Client, chainRegistry, nil)
		})
	})

	t.Run("succeeds with valid registries", func(t *testing.T) {
		chainRegistry := config.NewChainRegistry(map[string]*config.ChainConfig{})
		mcpRegistry := config.NewMCPServerRegistry(map[string]*config.MCPServerConfig{})
		service := NewSessionService(client.Client, chainRegistry, mcpRegistry)
		assert.NotNil(t, service)
	})
}

func TestSessionService_CreateSession(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("creates session with initial stage and agent", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert data",
			AgentType: "kubernetes",
			AlertType: "pod-crash",
			ChainID:   "k8s-analysis",
			Author:    "test@example.com",
		}

		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, req.SessionID, session.ID)
		assert.Equal(t, req.AlertData, session.AlertData)
		assert.Equal(t, req.AgentType, session.AgentType)
		assert.Equal(t, alertsession.StatusPending, session.Status)
		assert.NotZero(t, session.CreatedAt, "created_at should be set at submission")
		assert.Nil(t, session.StartedAt, "started_at should be nil until worker claims session")
		assert.NotNil(t, session.CurrentStageIndex)
		assert.Equal(t, 0, *session.CurrentStageIndex)

		// Verify stage created
		stages, err := client.Stage.Query().Where(stage.SessionIDEQ(session.ID)).All(ctx)
		require.NoError(t, err)
		assert.Len(t, stages, 1)
		assert.Equal(t, "Initial Analysis", stages[0].StageName)
		assert.Equal(t, 0, stages[0].StageIndex)
		assert.Equal(t, 1, stages[0].ExpectedAgentCount)

		// Verify agent execution created with correct defaults
		executions, err := client.AgentExecution.Query().All(ctx)
		require.NoError(t, err)
		assert.Len(t, executions, 1)
		assert.Equal(t, stages[0].ID, executions[0].StageID)
		assert.Equal(t, 1, executions[0].AgentIndex)
		assert.Equal(t, string(config.LLMBackendLangChain), executions[0].LlmBackend)
		assert.Equal(t, req.AgentType, executions[0].AgentName)
	})

	t.Run("validates required fields", func(t *testing.T) {
		tests := []struct {
			name    string
			req     models.CreateSessionRequest
			wantErr string
		}{
			{
				name:    "missing session_id",
				req:     models.CreateSessionRequest{AlertData: "data", AgentType: "k8s", ChainID: "chain"},
				wantErr: "session_id",
			},
			{
				name:    "missing alert_data",
				req:     models.CreateSessionRequest{SessionID: "sid", AgentType: "k8s", ChainID: "chain"},
				wantErr: "alert_data",
			},
			{
				name:    "missing agent_type",
				req:     models.CreateSessionRequest{SessionID: "sid", AlertData: "data", ChainID: "chain"},
				wantErr: "agent_type",
			},
			{
				name:    "missing chain_id",
				req:     models.CreateSessionRequest{SessionID: "sid", AlertData: "data", AgentType: "k8s"},
				wantErr: "chain_id",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := service.CreateSession(ctx, tt.req)
				require.Error(t, err)
				assert.True(t, IsValidationError(err))
			})
		}
	})

	t.Run("rejects duplicate session_id", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}

		_, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Try to create again with same ID
		_, err = service.CreateSession(ctx, req)
		require.Error(t, err)
		assert.Equal(t, ErrAlreadyExists, err)
	})

	t.Run("handles MCP selection", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
			MCPSelection: &models.MCPSelectionConfig{
				Servers: []models.MCPServerSelection{
					{Name: "kubernetes-server", Tools: []string{"kubectl-get"}},
				},
			},
		}

		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)
		assert.NotNil(t, session.McpSelection)
	})
}

func TestSessionService_GetSession(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("retrieves existing session", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		created, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		session, err := service.GetSession(ctx, created.ID, false)
		require.NoError(t, err)
		assert.Equal(t, created.ID, session.ID)
	})

	t.Run("loads edges when requested", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		created, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		session, err := service.GetSession(ctx, created.ID, true)
		require.NoError(t, err)
		assert.NotNil(t, session.Edges.Stages)
		assert.Len(t, session.Edges.Stages, 1)
		assert.Len(t, session.Edges.Stages[0].Edges.AgentExecutions, 1)
	})

	t.Run("returns ErrNotFound for missing session", func(t *testing.T) {
		_, err := service.GetSession(ctx, "nonexistent", false)
		require.Error(t, err)
		assert.Equal(t, ErrNotFound, err)
	})
}

func TestSessionService_ListSessions(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Create test sessions
	for i := 0; i < 5; i++ {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		_, err := service.CreateSession(ctx, req)
		require.NoError(t, err)
	}

	t.Run("lists all sessions", func(t *testing.T) {
		result, err := service.ListSessions(ctx, models.SessionFilters{})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, result.TotalCount, 5)
		assert.Len(t, result.Sessions, result.TotalCount)
	})

	t.Run("applies pagination", func(t *testing.T) {
		result, err := service.ListSessions(ctx, models.SessionFilters{
			Limit:  2,
			Offset: 0,
		})
		require.NoError(t, err)
		assert.Len(t, result.Sessions, 2)
		assert.Equal(t, 2, result.Limit)
	})

	t.Run("filters by status", func(t *testing.T) {
		result, err := service.ListSessions(ctx, models.SessionFilters{
			Status: string(alertsession.StatusPending),
		})
		require.NoError(t, err)
		for _, session := range result.Sessions {
			assert.Equal(t, alertsession.StatusPending, session.Status)
		}
	})

	t.Run("excludes soft-deleted by default", func(t *testing.T) {
		// Create and soft-delete a session
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "to delete",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		created, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = client.AlertSession.UpdateOneID(created.ID).
			SetDeletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		// List should exclude it
		result, err := service.ListSessions(ctx, models.SessionFilters{})
		require.NoError(t, err)
		for _, session := range result.Sessions {
			assert.NotEqual(t, created.ID, session.ID)
		}

		// List with include_deleted should show it
		resultWithDeleted, err := service.ListSessions(ctx, models.SessionFilters{
			IncludeDeleted: true,
		})
		require.NoError(t, err)
		found := false
		for _, session := range resultWithDeleted.Sessions {
			if session.ID == created.ID {
				found = true
				break
			}
		}
		assert.True(t, found)
	})
}

func TestSessionService_UpdateSessionStatus(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("updates status", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusInProgress)
		require.NoError(t, err)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusInProgress, updated.Status)
		assert.NotNil(t, updated.LastInteractionAt)
	})

	t.Run("sets completed_at for terminal states", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusCompleted)
		require.NoError(t, err)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCompleted, updated.Status)
		assert.NotNil(t, updated.CompletedAt)
	})

	t.Run("returns ErrNotFound for missing session", func(t *testing.T) {
		err := service.UpdateSessionStatus(ctx, "nonexistent", alertsession.StatusCompleted)
		require.Error(t, err)
		assert.Equal(t, ErrNotFound, err)
	})
}

func TestSessionService_FindOrphanedSessions(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("finds orphaned sessions", func(t *testing.T) {
		// Create in-progress session with old interaction time
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Set to in-progress with old timestamp
		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetLastInteractionAt(time.Now().Add(-2 * time.Hour)).
			Exec(ctx)
		require.NoError(t, err)

		// Find orphaned (timeout 1 hour)
		orphaned, err := service.FindOrphanedSessions(ctx, 1*time.Hour)
		require.NoError(t, err)
		assert.Len(t, orphaned, 1)
		assert.Equal(t, session.ID, orphaned[0].ID)
	})

	t.Run("excludes recent sessions", func(t *testing.T) {
		// Create recent in-progress session
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetLastInteractionAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		// Should not find it
		orphaned, err := service.FindOrphanedSessions(ctx, 1*time.Hour)
		require.NoError(t, err)
		for _, s := range orphaned {
			assert.NotEqual(t, session.ID, s.ID)
		}
	})
}

func TestSessionService_CancelSession(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := t.Context()

	t.Run("cancels in-progress session with reason", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusInProgress)
		require.NoError(t, err)

		reason := "duplicate of session abc"
		status, err := service.CancelSession(ctx, session.ID, "alice@example.com", &reason)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelling, status)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelling, updated.Status)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "alice@example.com", *updated.CancelledBy)
		require.NotNil(t, updated.CancelReason)
		assert.Equal(t, reason, *updated.CancelReason)
	})

	t.Run("cancels in-progress session without reason", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusInProgress)
		require.NoError(t, err)

		status, err := service.CancelSession(ctx, session.ID, "alice@example.com", nil)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelling, status)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelling, updated.Status)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "alice@example.com", *updated.CancelledBy)
		assert.Nil(t, updated.CancelReason)
	})

	t.Run("cancels pending session immediately", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		reason := "queued duplicate"
		status, err := service.CancelSession(ctx, session.ID, "bob@example.com", &reason)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelled, status)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelled, updated.Status)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "bob@example.com", *updated.CancelledBy)
		require.NotNil(t, updated.CancelReason)
		assert.Equal(t, reason, *updated.CancelReason)
		require.NotNil(t, updated.CompletedAt)
		require.NotNil(t, updated.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *updated.ReviewStatus)
		require.NotNil(t, updated.ReviewedAt)
	})

	t.Run("cancels pending session without reason", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		status, err := service.CancelSession(ctx, session.ID, "bob@example.com", nil)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelled, status)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelled, updated.Status)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "bob@example.com", *updated.CancelledBy)
		assert.Nil(t, updated.CancelReason)
		require.NotNil(t, updated.CompletedAt)
		require.NotNil(t, updated.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *updated.ReviewStatus)
	})

	t.Run("returns ErrNotFound for missing session", func(t *testing.T) {
		_, err := service.CancelSession(ctx, "nonexistent", "alice@example.com", nil)
		require.Error(t, err)
		assert.Equal(t, ErrNotFound, err)
	})

	t.Run("returns ErrNotCancellable for non-cancellable session", func(t *testing.T) {
		tests := []struct {
			name   string
			status alertsession.Status
		}{
			{name: "completed", status: alertsession.StatusCompleted},
			{name: "failed", status: alertsession.StatusFailed},
			{name: "cancelled", status: alertsession.StatusCancelled},
			{name: "timed_out", status: alertsession.StatusTimedOut},
			{name: "cancelling", status: alertsession.StatusCancelling},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := models.CreateSessionRequest{
					SessionID: uuid.New().String(),
					AlertData: "test alert",
					AgentType: "kubernetes",
					ChainID:   "k8s-analysis",
				}
				session, err := service.CreateSession(ctx, req)
				require.NoError(t, err)

				err = client.AlertSession.UpdateOneID(session.ID).
					SetStatus(tt.status).
					Exec(ctx)
				require.NoError(t, err)

				_, err = service.CancelSession(ctx, session.ID, "alice@example.com", nil)
				require.Error(t, err)
				assert.Equal(t, ErrNotCancellable, err)
			})
		}
	})

	t.Run("does not overwrite actor on already-cancelling session", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusInProgress)
		require.NoError(t, err)

		firstReason := "first cancel"
		_, err = service.CancelSession(ctx, session.ID, "alice@example.com", &firstReason)
		require.NoError(t, err)

		secondReason := "second cancel"
		_, err = service.CancelSession(ctx, session.ID, "eve@example.com", &secondReason)
		require.Error(t, err)
		assert.Equal(t, ErrNotCancellable, err)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "alice@example.com", *updated.CancelledBy)
		require.NotNil(t, updated.CancelReason)
		assert.Equal(t, firstReason, *updated.CancelReason)
	})
}

func TestSessionService_SoftDeleteOldSessions(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("soft deletes old completed sessions", func(t *testing.T) {
		// Create old completed session
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Set completed 100 days ago
		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCompleted).
			SetCompletedAt(time.Now().Add(-100 * 24 * time.Hour)).
			Exec(ctx)
		require.NoError(t, err)

		// Soft delete old sessions (90 day retention)
		count, err := service.SoftDeleteOldSessions(ctx, 90)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, count, 1)

		// Verify soft deleted
		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.NotNil(t, updated.DeletedAt)
	})

	t.Run("preserves recent sessions", func(t *testing.T) {
		// Create recent completed session
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCompleted).
			SetCompletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		// Soft delete old sessions
		_, err = service.SoftDeleteOldSessions(ctx, 90)
		require.NoError(t, err)

		// Should not be deleted
		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Nil(t, updated.DeletedAt)
	})

	t.Run("soft deletes old pending sessions", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test-pending",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Backdate created_at to 100 days ago (session stays pending, never claimed)
		err = client.AlertSession.UpdateOneID(session.ID).
			SetCreatedAt(time.Now().Add(-100 * 24 * time.Hour)).
			Exec(ctx)
		require.NoError(t, err)

		count, err := service.SoftDeleteOldSessions(ctx, 90)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, count, 1)

		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.NotNil(t, updated.DeletedAt)
	})
}

func TestSessionService_RestoreSession(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("restores soft-deleted session", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Soft delete
		err = client.AlertSession.UpdateOneID(session.ID).
			SetDeletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		// Restore
		err = service.RestoreSession(ctx, session.ID)
		require.NoError(t, err)

		// Verify restored
		updated, err := service.GetSession(ctx, session.ID, false)
		require.NoError(t, err)
		assert.Nil(t, updated.DeletedAt)
	})

	t.Run("returns ErrNotFound for missing session", func(t *testing.T) {
		err := service.RestoreSession(ctx, "nonexistent")
		require.Error(t, err)
		assert.Equal(t, ErrNotFound, err)
	})
}

func TestSessionService_SearchSessions(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("searches alert_data", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "critical error in production cluster",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Search for "critical error" (plain text query)
		results, err := service.SearchSessions(ctx, "critical error", 10)
		require.NoError(t, err)

		found := false
		for _, s := range results {
			if s.ID == session.ID {
				found = true
				break
			}
		}
		assert.True(t, found)
	})

	t.Run("searches final_analysis", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "test alert",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		// Add final analysis
		err = client.AlertSession.UpdateOneID(session.ID).
			SetFinalAnalysis("memory leak detected in application").
			Exec(ctx)
		require.NoError(t, err)

		// Search (plain text query)
		results, err := service.SearchSessions(ctx, "memory leak", 10)
		require.NoError(t, err)

		found := false
		for _, s := range results {
			if s.ID == session.ID {
				found = true
				break
			}
		}
		assert.True(t, found)
	})
}

// ────────────────────────────────────────────────────────────
// Dashboard Service Methods
// ────────────────────────────────────────────────────────────

// seedDashboardSession creates a completed session with stages, LLM and MCP
// interactions for dashboard tests. Returns the session ID.
func seedDashboardSession(
	t *testing.T,
	client *ent.Client,
	alertData, alertType, chainID string,
	inputTokens, outputTokens, totalTokens int,
	mcpCount int,
) string {
	t.Helper()
	ctx := context.Background()
	sessionID := uuid.New().String()
	now := time.Now()
	started := now.Add(-5 * time.Second)
	completed := now

	// Create session.
	sess := client.AlertSession.Create().
		SetID(sessionID).
		SetAlertData(alertData).
		SetAlertType(alertType).
		SetChainID(chainID).
		SetAgentType("kubernetes").
		SetStatus(alertsession.StatusCompleted).
		SetStartedAt(started).
		SetCompletedAt(completed).
		SetFinalAnalysis("Investigation result for " + alertData).
		SetExecutiveSummary("Summary for " + alertData).
		SetNillableAuthor(strPtr("test-author")).
		SaveX(ctx)

	// Create a completed stage.
	stg := client.Stage.Create().
		SetID(uuid.New().String()).
		SetSessionID(sess.ID).
		SetStageName("analysis").
		SetStageIndex(1).
		SetExpectedAgentCount(1).
		SetStatus(stage.StatusCompleted).
		SetStartedAt(started).
		SetCompletedAt(completed).
		SaveX(ctx)

	// Create agent execution.
	exec := client.AgentExecution.Create().
		SetID(uuid.New().String()).
		SetSessionID(sess.ID).
		SetStageID(stg.ID).
		SetAgentName("TestAgent").
		SetAgentIndex(1).
		SetLlmBackend(string(config.LLMBackendLangChain)).
		SetStartedAt(started).
		SetStatus("completed").
		SaveX(ctx)

	// Create LLM interactions with token counts.
	client.LLMInteraction.Create().
		SetID(uuid.New().String()).
		SetSessionID(sess.ID).
		SetStageID(stg.ID).
		SetExecutionID(exec.ID).
		SetInteractionType(llminteraction.InteractionTypeIteration).
		SetModelName("test-model").
		SetLlmRequest(map[string]interface{}{}).
		SetLlmResponse(map[string]interface{}{}).
		SetInputTokens(inputTokens).
		SetOutputTokens(outputTokens).
		SetTotalTokens(totalTokens).
		SaveX(ctx)

	// Create MCP interactions.
	for i := 0; i < mcpCount; i++ {
		client.MCPInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetInteractionType(mcpinteraction.InteractionTypeToolCall).
			SetServerName("test-server").
			SetToolName(fmt.Sprintf("tool_%d", i)).
			SaveX(ctx)
	}

	return sessionID
}

func strPtr(s string) *string { return &s }

func assertStatusReviewJSON(t *testing.T, status *models.SessionStatusResponse, reviewStatus, assignee, qualityRating, actionTaken, investigationFeedback any) {
	t.Helper()
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	for _, key := range []string{"review_status", "assignee", "quality_rating", "action_taken", "investigation_feedback"} {
		_, ok := m[key]
		require.True(t, ok, "json key %s must be present", key)
	}
	assert.Equal(t, reviewStatus, m["review_status"])
	assert.Equal(t, assignee, m["assignee"])
	assert.Equal(t, qualityRating, m["quality_rating"])
	assert.Equal(t, actionTaken, m["action_taken"])
	assert.Equal(t, investigationFeedback, m["investigation_feedback"])
}

func TestSessionService_GetSessionDetail(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("returns enriched detail for completed session", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"CPU alert data", "pod-crash", "k8s-analysis",
			100, 50, 150, 2)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		// Core fields.
		assert.Equal(t, sessionID, detail.ID)
		assert.Equal(t, "CPU alert data", detail.AlertData)
		require.NotNil(t, detail.AlertType)
		assert.Equal(t, "pod-crash", *detail.AlertType)
		assert.Equal(t, "completed", detail.Status)
		assert.Equal(t, "k8s-analysis", detail.ChainID)
		require.NotNil(t, detail.Author)
		assert.Equal(t, "test-author", *detail.Author)
		assert.Nil(t, detail.CancelledBy)
		assert.Nil(t, detail.CancelReason)

		// Analysis results.
		require.NotNil(t, detail.FinalAnalysis)
		assert.Contains(t, *detail.FinalAnalysis, "CPU alert data")
		require.NotNil(t, detail.ExecutiveSummary)
		assert.Contains(t, *detail.ExecutiveSummary, "CPU alert data")
		assert.Nil(t, detail.Labels)
		detailRaw, err := json.Marshal(detail)
		require.NoError(t, err)
		assert.Contains(t, string(detailRaw), `"labels":null`)

		// Computed stats.
		assert.Equal(t, 1, detail.LLMInteractionCount)
		assert.Equal(t, 2, detail.MCPInteractionCount)
		assert.Equal(t, int64(100), detail.InputTokens)
		assert.Equal(t, int64(50), detail.OutputTokens)
		assert.Equal(t, int64(150), detail.TotalTokens)
		assert.Equal(t, int64(0), detail.ThinkingTokens)
		assert.Equal(t, int64(0), detail.CacheReadTokens)
		assert.Equal(t, int64(0), detail.CacheCreationTokens)
		assert.Equal(t, 1, detail.TotalStages)
		assert.Equal(t, 1, detail.CompletedStages)
		assert.Equal(t, 0, detail.FailedStages)
		assert.Equal(t, false, detail.HasParallelStages)
		assert.Equal(t, false, detail.HasActionStages)
		assert.Equal(t, true, detail.ChatEnabled, "chat should be enabled by default (no Chat config on chain)")
		assert.Nil(t, detail.ChatID, "no chat created yet")
		assert.Equal(t, 0, detail.ChatMessageCount)

		// Duration.
		require.NotNil(t, detail.DurationMs)
		assert.Greater(t, *detail.DurationMs, int64(0))

		// Review fields nil when not set.
		assert.Nil(t, detail.ReviewStatus)
		assert.Nil(t, detail.Assignee)
		assert.Nil(t, detail.QualityRating)
		assert.Nil(t, detail.ActionTaken)
		assert.Nil(t, detail.InvestigationFeedback)
		assert.False(t, detail.FeedbackEdited)

		// Stages.
		require.Len(t, detail.Stages, 1)
		assert.Equal(t, "analysis", detail.Stages[0].StageName)
		assert.Equal(t, 1, detail.Stages[0].StageIndex)
		assert.Equal(t, "investigation", detail.Stages[0].StageType)
		assert.Equal(t, "completed", detail.Stages[0].Status)
		assert.Equal(t, 1, detail.Stages[0].ExpectedAgentCount)

		// Execution overviews on single-agent stage.
		require.Len(t, detail.Stages[0].Executions, 1)
		eo := detail.Stages[0].Executions[0]
		assert.Equal(t, "TestAgent", eo.AgentName)
		assert.Equal(t, 1, eo.AgentIndex)
		assert.Equal(t, "completed", eo.Status)
		assert.Equal(t, string(config.LLMBackendLangChain), eo.LLMBackend)
		assert.Equal(t, int64(100), eo.InputTokens)
		assert.Equal(t, int64(50), eo.OutputTokens)
		assert.Equal(t, int64(150), eo.TotalTokens)
	})

	t.Run("sums cache and thinking tokens onto the session detail", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("cache alert").
			SetAlertType("test").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("analysis").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		exec := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("TestAgent").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendNativeGemini)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.LLMInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetInteractionType(llminteraction.InteractionTypeIteration).
			SetModelName("gemini-2.5-pro").
			SetLlmRequest(map[string]interface{}{}).
			SetLlmResponse(map[string]interface{}{}).
			SetInputTokens(100).
			SetOutputTokens(20).
			SetTotalTokens(200).
			SetThinkingTokens(30).
			SetCacheReadTokens(40).
			SetCacheCreationTokens(10).
			SaveX(ctx)
		client.LLMInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetInteractionType(llminteraction.InteractionTypeIteration).
			SetModelName("gemini-2.5-pro").
			SetLlmRequest(map[string]interface{}{}).
			SetLlmResponse(map[string]interface{}{}).
			SetInputTokens(50).
			SetOutputTokens(10).
			SetTotalTokens(80).
			SetThinkingTokens(5).
			SetCacheReadTokens(15).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.Equal(t, int64(150), detail.InputTokens)
		assert.Equal(t, int64(30), detail.OutputTokens)
		assert.Equal(t, int64(280), detail.TotalTokens)
		assert.Equal(t, int64(35), detail.ThinkingTokens)
		assert.Equal(t, int64(55), detail.CacheReadTokens)
		assert.Equal(t, int64(10), detail.CacheCreationTokens)

		require.Len(t, detail.Stages, 1)
		require.Len(t, detail.Stages[0].Executions, 1)
		eo := detail.Stages[0].Executions[0]
		assert.Equal(t, int64(150), eo.InputTokens)
		assert.Equal(t, int64(30), eo.OutputTokens)
		assert.Equal(t, int64(280), eo.TotalTokens)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc", Search: "cache alert",
		})
		require.NoError(t, err)
		var item *models.DashboardSessionItem
		for i := range list.Sessions {
			if list.Sessions[i].ID == sessionID {
				item = &list.Sessions[i]
				break
			}
		}
		require.NotNil(t, item)
		assert.Equal(t, int64(150), item.InputTokens)
		assert.Equal(t, int64(30), item.OutputTokens)
		assert.Equal(t, int64(280), item.TotalTokens)
		assert.Equal(t, int64(35), item.ThinkingTokens)
		assert.Equal(t, int64(55), item.CacheReadTokens)
		assert.Equal(t, int64(10), item.CacheCreationTokens)
		assert.Equal(t, 2, item.LLMInteractionCount)
	})

	t.Run("returns execution overviews with parallel agents and per-execution tokens", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("parallel alert").
			SetAlertType("test").
			SetChainID("parallel-chain").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Investigation").
			SetStageIndex(0).
			SetExpectedAgentCount(2).
			SetParallelType(stage.ParallelTypeMultiAgent).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		exec1 := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName(config.AgentNameKubernetes).
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendNativeGemini)).
			SetLlmProvider("gemini-2.5-pro").
			SetModelName("gemini-2.5-pro").
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		exec2 := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("ArgoCDAgent").
			SetAgentIndex(2).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		// Two LLM interactions for exec1 (tokens should be summed).
		for _, tokens := range [][3]int{{200, 30, 230}, {100, 20, 120}} {
			client.LLMInteraction.Create().
				SetID(uuid.New().String()).
				SetSessionID(sess.ID).
				SetStageID(stg.ID).
				SetExecutionID(exec1.ID).
				SetInteractionType(llminteraction.InteractionTypeIteration).
				SetModelName("gemini-2.5-pro").
				SetLlmRequest(map[string]interface{}{}).
				SetLlmResponse(map[string]interface{}{}).
				SetInputTokens(tokens[0]).
				SetOutputTokens(tokens[1]).
				SetTotalTokens(tokens[2]).
				SaveX(ctx)
		}

		// One LLM interaction for exec2.
		client.LLMInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec2.ID).
			SetInteractionType(llminteraction.InteractionTypeIteration).
			SetModelName("gemini-2.5-flash").
			SetLlmRequest(map[string]interface{}{}).
			SetLlmResponse(map[string]interface{}{}).
			SetInputTokens(50).
			SetOutputTokens(10).
			SetTotalTokens(60).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		// Stage should be parallel.
		require.Len(t, detail.Stages, 1)
		assert.True(t, detail.HasParallelStages)
		require.NotNil(t, detail.Stages[0].ParallelType)
		assert.Equal(t, "multi_agent", *detail.Stages[0].ParallelType)

		// Two execution overviews, ordered by agent_index.
		require.Len(t, detail.Stages[0].Executions, 2)

		eo1 := detail.Stages[0].Executions[0]
		assert.Equal(t, exec1.ID, eo1.ExecutionID)
		assert.Equal(t, config.AgentNameKubernetes, eo1.AgentName)
		assert.Equal(t, 1, eo1.AgentIndex)
		assert.Equal(t, "completed", eo1.Status)
		assert.Equal(t, string(config.LLMBackendNativeGemini), eo1.LLMBackend)
		require.NotNil(t, eo1.LLMProvider)
		assert.Equal(t, "gemini-2.5-pro", *eo1.LLMProvider)
		require.NotNil(t, eo1.ModelName)
		assert.Equal(t, "gemini-2.5-pro", *eo1.ModelName)
		// Tokens summed across two interactions: 200+100=300, 30+20=50, 230+120=350.
		assert.Equal(t, int64(300), eo1.InputTokens)
		assert.Equal(t, int64(50), eo1.OutputTokens)
		assert.Equal(t, int64(350), eo1.TotalTokens)

		eo2 := detail.Stages[0].Executions[1]
		assert.Equal(t, exec2.ID, eo2.ExecutionID)
		assert.Equal(t, "ArgoCDAgent", eo2.AgentName)
		assert.Equal(t, 2, eo2.AgentIndex)
		assert.Equal(t, string(config.LLMBackendLangChain), eo2.LLMBackend)
		assert.Nil(t, eo2.LLMProvider)
		assert.Nil(t, eo2.ModelName)
		assert.Equal(t, int64(50), eo2.InputTokens)
		assert.Equal(t, int64(10), eo2.OutputTokens)
		assert.Equal(t, int64(60), eo2.TotalTokens)
	})

	t.Run("returns sub-agents nested under orchestrator", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("orchestrator test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Orchestration").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		orchestrator := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("TestOrchestrator").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		task1 := "Find 5xx errors"
		sub1 := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("LogAnalyzer").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendNativeGemini)).
			SetParentExecutionID(orchestrator.ID).
			SetTask(task1).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		task2 := "Check latency metrics"
		sub2 := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("MetricChecker").
			SetAgentIndex(2).
			SetLlmBackend(string(config.LLMBackendNativeGemini)).
			SetParentExecutionID(orchestrator.ID).
			SetTask(task2).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		// Create LLM interactions for token aggregation.
		for _, exec := range []struct {
			id     string
			tokens [3]int
		}{
			{orchestrator.ID, [3]int{100, 30, 130}},
			{sub1.ID, [3]int{200, 50, 250}},
			{sub2.ID, [3]int{150, 40, 190}},
		} {
			client.LLMInteraction.Create().
				SetID(uuid.New().String()).
				SetSessionID(sess.ID).
				SetStageID(stg.ID).
				SetExecutionID(exec.id).
				SetInteractionType(llminteraction.InteractionTypeIteration).
				SetModelName("test-model").
				SetLlmRequest(map[string]interface{}{}).
				SetLlmResponse(map[string]interface{}{}).
				SetInputTokens(exec.tokens[0]).
				SetOutputTokens(exec.tokens[1]).
				SetTotalTokens(exec.tokens[2]).
				SaveX(ctx)
		}

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		require.Len(t, detail.Stages, 1)
		require.Len(t, detail.Stages[0].Executions, 1, "only the top-level orchestrator should appear")

		orch := detail.Stages[0].Executions[0]
		assert.Equal(t, orchestrator.ID, orch.ExecutionID)
		assert.Equal(t, "TestOrchestrator", orch.AgentName)
		assert.Nil(t, orch.ParentExecutionID)
		assert.Nil(t, orch.Task)
		assert.Equal(t, int64(450), orch.InputTokens, "parent should include sub-agent tokens")
		assert.Equal(t, int64(120), orch.OutputTokens)
		assert.Equal(t, int64(570), orch.TotalTokens)

		require.Len(t, orch.SubAgents, 2)

		sa1 := orch.SubAgents[0]
		assert.Equal(t, sub1.ID, sa1.ExecutionID)
		assert.Equal(t, "LogAnalyzer", sa1.AgentName)
		assert.Equal(t, 1, sa1.AgentIndex)
		require.NotNil(t, sa1.ParentExecutionID)
		assert.Equal(t, orchestrator.ID, *sa1.ParentExecutionID)
		require.NotNil(t, sa1.Task)
		assert.Equal(t, task1, *sa1.Task)
		assert.Equal(t, int64(200), sa1.InputTokens)
		assert.Equal(t, int64(50), sa1.OutputTokens)
		assert.Equal(t, int64(250), sa1.TotalTokens)

		sa2 := orch.SubAgents[1]
		assert.Equal(t, sub2.ID, sa2.ExecutionID)
		assert.Equal(t, "MetricChecker", sa2.AgentName)
		assert.Equal(t, 2, sa2.AgentIndex)
		require.NotNil(t, sa2.ParentExecutionID)
		assert.Equal(t, orchestrator.ID, *sa2.ParentExecutionID)
		require.NotNil(t, sa2.Task)
		assert.Equal(t, task2, *sa2.Task)
		assert.Equal(t, int64(150), sa2.InputTokens)
		assert.Equal(t, int64(40), sa2.OutputTokens)
		assert.Equal(t, int64(190), sa2.TotalTokens)
	})

	t.Run("chat_enabled false when chain explicitly disables chat", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"chat disabled test", "test-no-chat", "chat-disabled-chain",
			10, 5, 15, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.Equal(t, false, detail.ChatEnabled, "chat should be disabled when chain sets Chat.Enabled=false")
	})

	t.Run("chat_enabled true when chat block omits enabled", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"chat omitted enabled test", "test-omitted-chat", "chat-omitted-enabled-chain",
			10, 5, 15, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, detail.ChatEnabled)
	})

	t.Run("populates fallback metadata in execution overview from timeline events", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("fallback test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("analysis").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		origProvider := "gemini-pro"
		origBackend := string(config.LLMBackendNativeGemini)
		exec := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName(config.AgentNameKubernetes).
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetLlmProvider("openai-gpt4").
			SetModelName("gpt-4o").
			SetOriginalLlmProvider(origProvider).
			SetOriginalLlmBackend(origBackend).
			SetOriginalModelName("gemini-2.5-pro").
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.LLMInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetInteractionType(llminteraction.InteractionTypeIteration).
			SetModelName("test-model").
			SetLlmRequest(map[string]interface{}{}).
			SetLlmResponse(map[string]interface{}{}).
			SetInputTokens(100).
			SetOutputTokens(50).
			SetTotalTokens(150).
			SaveX(ctx)

		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetAgentExecutionID(exec.ID).
			SetSequenceNumber(1).
			SetEventType(timelineevent.EventTypeProviderFallback).
			SetContent("Provider fallback: gemini-pro → openai-gpt4").
			SetMetadata(map[string]interface{}{
				"original_provider": origProvider,
				"original_backend":  origBackend,
				"fallback_provider": "openai-gpt4",
				"fallback_backend":  string(config.LLMBackendLangChain),
				"reason":            "LLM error: model not found (code: provider_error, retryable: false)",
				"error_code":        "provider_error",
				"attempt":           float64(1),
			}).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		require.Len(t, detail.Stages, 1)
		require.Len(t, detail.Stages[0].Executions, 1)

		eo := detail.Stages[0].Executions[0]
		assert.Equal(t, exec.ID, eo.ExecutionID)
		require.NotNil(t, eo.OriginalLLMProvider)
		assert.Equal(t, origProvider, *eo.OriginalLLMProvider)
		require.NotNil(t, eo.OriginalLLMBackend)
		assert.Equal(t, origBackend, *eo.OriginalLLMBackend)
		require.NotNil(t, eo.ModelName)
		assert.Equal(t, "gpt-4o", *eo.ModelName)
		require.NotNil(t, eo.OriginalModelName)
		assert.Equal(t, "gemini-2.5-pro", *eo.OriginalModelName)

		require.NotNil(t, eo.FallbackReason, "fallback_reason should be populated")
		assert.Contains(t, *eo.FallbackReason, "model not found")
		require.NotNil(t, eo.FallbackErrorCode, "fallback_error_code should be populated")
		assert.Equal(t, "provider_error", *eo.FallbackErrorCode)
		require.NotNil(t, eo.FallbackAttempt, "fallback_attempt should be populated")
		assert.Equal(t, 1, *eo.FallbackAttempt)
	})

	t.Run("keeps latest fallback attempt when multiple fallbacks for same execution", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("multi-fallback test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("analysis").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		exec := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName(config.AgentNameKubernetes).
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetLlmProvider("fallback-2").
			SetOriginalLlmProvider("primary").
			SetOriginalLlmBackend(string(config.LLMBackendNativeGemini)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.LLMInteraction.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetInteractionType(llminteraction.InteractionTypeIteration).
			SetModelName("test-model").
			SetLlmRequest(map[string]interface{}{}).
			SetLlmResponse(map[string]interface{}{}).
			SetInputTokens(10).
			SetOutputTokens(5).
			SetTotalTokens(15).
			SaveX(ctx)

		// First fallback event (attempt 1)
		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetAgentExecutionID(exec.ID).
			SetSequenceNumber(1).
			SetEventType(timelineevent.EventTypeProviderFallback).
			SetContent("Provider fallback: primary → fallback-1").
			SetMetadata(map[string]interface{}{
				"reason":     "first error",
				"error_code": "max_retries",
				"attempt":    float64(1),
			}).
			SaveX(ctx)

		// Second fallback event (attempt 2) — this should win
		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetExecutionID(exec.ID).
			SetAgentExecutionID(exec.ID).
			SetSequenceNumber(2).
			SetEventType(timelineevent.EventTypeProviderFallback).
			SetContent("Provider fallback: fallback-1 → fallback-2").
			SetMetadata(map[string]interface{}{
				"reason":     "second error",
				"error_code": "credentials",
				"attempt":    float64(2),
			}).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		require.Len(t, detail.Stages[0].Executions, 1)
		eo := detail.Stages[0].Executions[0]

		require.NotNil(t, eo.FallbackReason)
		assert.Equal(t, "second error", *eo.FallbackReason, "should keep the latest attempt")
		require.NotNil(t, eo.FallbackErrorCode)
		assert.Equal(t, "credentials", *eo.FallbackErrorCode)
		require.NotNil(t, eo.FallbackAttempt)
		assert.Equal(t, 2, *eo.FallbackAttempt)
	})

	t.Run("no fallback fields when execution has no fallback events", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"no-fallback test", "pod-crash", "k8s-analysis",
			100, 50, 150, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		require.Len(t, detail.Stages[0].Executions, 1)
		eo := detail.Stages[0].Executions[0]
		assert.Nil(t, eo.FallbackReason)
		assert.Nil(t, eo.FallbackErrorCode)
		assert.Nil(t, eo.FallbackAttempt)
		assert.Nil(t, eo.OriginalLLMProvider)
		assert.Nil(t, eo.OriginalLLMBackend)
	})

	t.Run("has_action_stages is true when session contains action stage", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-5 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("action stage test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Investigation").
			SetStageIndex(0).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Remediation").
			SetStageIndex(1).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(true).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, detail.HasActionStages)
		require.NotNil(t, detail.ActionsExecuted)
		assert.True(t, *detail.ActionsExecuted)
	})

	t.Run("has_action_stages is false when session has no action stages", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"no action stages", "pod-crash", "k8s-analysis",
			100, 50, 150, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.False(t, detail.HasActionStages)
		assert.Nil(t, detail.ActionsExecuted)
	})

	t.Run("has_action_stages is true when action stage exists but no actions executed", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-5 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("action no exec test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Investigation").
			SetStageIndex(0).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Remediation").
			SetStageIndex(1).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(false).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, detail.HasActionStages, "action stage with actions_executed=false should set HasActionStages")
		require.NotNil(t, detail.ActionsExecuted)
		assert.False(t, *detail.ActionsExecuted)
	})

	t.Run("has_action_stages is false when action stage has nil actions_executed", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-5 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("action nil exec test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Remediation").
			SetStageIndex(0).
			SetStageType(stage.StageTypeAction).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.False(t, detail.HasActionStages, "action stage with nil actions_executed should not set HasActionStages")
		assert.Nil(t, detail.ActionsExecuted)
	})

	t.Run("actions_executed is true when any action stage took actions", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-5 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("multi action stage test").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Investigation").
			SetStageIndex(0).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Remediation 1").
			SetStageIndex(1).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(false).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Remediation 2").
			SetStageIndex(2).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(true).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, detail.HasActionStages)
		require.NotNil(t, detail.ActionsExecuted)
		assert.True(t, *detail.ActionsExecuted, "should be true when any action stage took actions")
	})

	t.Run("stage overviews carry actions_executed for action and post_investigation stages", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"Stage actions data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
		seedTypedStage(t, client.Client, sessionID, "Remediation", 2, stage.StageTypeAction, new(false))
		seedTypedStage(t, client.Client, sessionID, "file-ticket", 3, stage.StageTypePostInvestigation, new(true))
		seedTypedStage(t, client.Client, sessionID, "notify", 4, stage.StageTypePostInvestigation, nil)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.Len(t, detail.Stages, 4)

		byName := make(map[string]models.StageOverview, len(detail.Stages))
		for _, s := range detail.Stages {
			byName[s.StageName] = s
		}
		for name, s := range byName {
			if s.StageIndex == 1 {
				assert.Nil(t, s.ActionsExecuted, "investigation stage %q has no actions_executed", name)
			}
		}
		require.NotNil(t, byName["Remediation"].ActionsExecuted)
		assert.False(t, *byName["Remediation"].ActionsExecuted)
		require.NotNil(t, byName["file-ticket"].ActionsExecuted)
		assert.True(t, *byName["file-ticket"].ActionsExecuted)
		assert.Nil(t, byName["notify"].ActionsExecuted)

		// Session-level aggregates keep counting action stages only.
		assert.True(t, detail.HasActionStages)
		require.NotNil(t, detail.ActionsExecuted)
		assert.False(t, *detail.ActionsExecuted)
	})

	t.Run("includes review fields when session has review data", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"reviewed session", "pod-crash", "k8s-analysis",
			100, 50, 150, 0)

		client.AlertSession.UpdateOneID(sessionID).
			SetReviewStatus(alertsession.ReviewStatusReviewed).
			SetAssignee("reviewer@test.com").
			SetQualityRating(alertsession.QualityRatingPartiallyAccurate).
			SetActionTaken("escalated to platform team").
			SetInvestigationFeedback("missed the root cause").
			ExecX(ctx)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)

		require.NotNil(t, detail.ReviewStatus)
		assert.Equal(t, "reviewed", *detail.ReviewStatus)
		require.NotNil(t, detail.Assignee)
		assert.Equal(t, "reviewer@test.com", *detail.Assignee)
		require.NotNil(t, detail.QualityRating)
		assert.Equal(t, "partially_accurate", *detail.QualityRating)
		require.NotNil(t, detail.ActionTaken)
		assert.Equal(t, "escalated to platform team", *detail.ActionTaken)
		require.NotNil(t, detail.InvestigationFeedback)
		assert.Equal(t, "missed the root cause", *detail.InvestigationFeedback)
	})

	t.Run("returns ErrNotFound for nonexistent session", func(t *testing.T) {
		_, err := service.GetSessionDetail(ctx, "nonexistent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("excludes soft-deleted session", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"soft-deleted detail", "pod-crash", "k8s-analysis",
			10, 5, 15, 0)

		err := client.AlertSession.UpdateOneID(sessionID).
			SetDeletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		_, err = service.GetSessionDetail(ctx, sessionID)
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestSessionService_GetSessionSummary(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("returns correct token aggregation", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"summary test", "pod-crash", "k8s-analysis",
			200, 100, 300, 3)

		summary, err := service.GetSessionSummary(ctx, sessionID)
		require.NoError(t, err)

		assert.Equal(t, sessionID, summary.SessionID)
		assert.Equal(t, 4, summary.TotalInteractions) // 1 LLM + 3 MCP
		assert.Equal(t, 1, summary.LLMInteractions)
		assert.Equal(t, 3, summary.MCPInteractions)
		assert.Equal(t, int64(200), summary.InputTokens)
		assert.Equal(t, int64(100), summary.OutputTokens)
		assert.Equal(t, int64(300), summary.TotalTokens)
		require.NotNil(t, summary.TotalDurationMs)
		assert.Greater(t, *summary.TotalDurationMs, int64(0))

		assert.Equal(t, 1, summary.ChainStatistics.TotalStages)
		assert.Equal(t, 1, summary.ChainStatistics.CompletedStages)
		assert.Equal(t, 0, summary.ChainStatistics.FailedStages)

		// No score seeded — score fields should be nil.
		assert.Nil(t, summary.TotalScore)
		assert.Nil(t, summary.ScoringStatus)
	})

	t.Run("includes score when present", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"scored summary", "pod-crash", "k8s-analysis",
			100, 50, 150, 0)

		client.SessionScore.Create().
			SetID(uuid.New().String()).
			SetSessionID(sessionID).
			SetTotalScore(82).
			SetScoreTriggeredBy("test").
			SetStatus(sessionscore.StatusCompleted).
			SaveX(ctx)

		summary, err := service.GetSessionSummary(ctx, sessionID)
		require.NoError(t, err)

		require.NotNil(t, summary.TotalScore)
		assert.Equal(t, 82, *summary.TotalScore)
		require.NotNil(t, summary.ScoringStatus)
		assert.Equal(t, "completed", *summary.ScoringStatus)
	})

	t.Run("in-progress rescore preserves completed score", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"rescore summary", "pod-crash", "k8s-analysis",
			100, 50, 150, 0)

		client.SessionScore.Create().
			SetID(uuid.New().String()).
			SetSessionID(sessionID).
			SetTotalScore(75).
			SetScoreTriggeredBy("auto").
			SetStatus(sessionscore.StatusCompleted).
			SetStartedAt(time.Now().Add(-time.Minute)).
			SaveX(ctx)

		client.SessionScore.Create().
			SetID(uuid.New().String()).
			SetSessionID(sessionID).
			SetScoreTriggeredBy("user").
			SetStatus(sessionscore.StatusInProgress).
			SaveX(ctx)

		summary, err := service.GetSessionSummary(ctx, sessionID)
		require.NoError(t, err)

		require.NotNil(t, summary.ScoringStatus)
		assert.Equal(t, "in_progress", *summary.ScoringStatus, "status should reflect latest (in-progress) row")

		require.NotNil(t, summary.TotalScore)
		assert.Equal(t, 75, *summary.TotalScore, "score should come from the last completed row")
	})

	t.Run("returns ErrNotFound for nonexistent session", func(t *testing.T) {
		_, err := service.GetSessionSummary(ctx, "nonexistent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("excludes soft-deleted session", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"soft-deleted summary", "pod-crash", "k8s-analysis",
			10, 5, 15, 0)

		err := client.AlertSession.UpdateOneID(sessionID).
			SetDeletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		_, err = service.GetSessionSummary(ctx, sessionID)
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestSessionService_CostAggregation(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("multi-model partial completeness on detail and summary", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-partial")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "priced-model", 100, 50, 150, floatPtr(0.012), 0)
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "unpriced-model", 200, 100, 300, nil, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, detail.CostEstimationEnabled)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.InDelta(t, 0.012, *detail.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessPartial, detail.CostCompleteness)
		require.NotNil(t, detail.UnpricedInteractionCount)
		assert.Equal(t, 1, *detail.UnpricedInteractionCount)

		summary, err := service.GetSessionSummary(ctx, sessionID)
		require.NoError(t, err)
		assert.True(t, summary.CostEstimationEnabled)
		require.NotNil(t, summary.EstimatedCostUsd)
		assert.InDelta(t, 0.012, *summary.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessPartial, summary.CostCompleteness)
		require.NotNil(t, summary.UnpricedInteractionCount)
		assert.Equal(t, 1, *summary.UnpricedInteractionCount)

		require.Len(t, detail.Stages, 1)
		require.Len(t, detail.Stages[0].Executions, 1)
		eo := detail.Stages[0].Executions[0]
		require.NotNil(t, eo.EstimatedCostUsd)
		assert.InDelta(t, 0.012, *eo.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessPartial, eo.CostCompleteness)
		require.NotNil(t, eo.UnpricedInteractionCount)
		assert.Equal(t, 1, *eo.UnpricedInteractionCount)
	})

	t.Run("pre-feature null cost rows yield none completeness", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-none")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "old-model", 100, 50, 150, nil, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.Equal(t, 0.0, *detail.EstimatedCostUsd)
		assert.Equal(t, models.CostCompletenessNone, detail.CostCompleteness)
		require.NotNil(t, detail.UnpricedInteractionCount)
		assert.Equal(t, 1, *detail.UnpricedInteractionCount)
	})

	t.Run("explicit zero cost is complete not unpriced", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-zero")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "free-model", 10, 5, 15, floatPtr(0.0), 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.Equal(t, 0.0, *detail.EstimatedCostUsd)
		assert.Equal(t, models.CostCompletenessComplete, detail.CostCompleteness)
		require.NotNil(t, detail.UnpricedInteractionCount)
		assert.Equal(t, 0, *detail.UnpricedInteractionCount)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.True(t, list.CostEstimationEnabled)
		var item *models.DashboardSessionItem
		for i := range list.Sessions {
			if list.Sessions[i].ID == sessionID {
				item = &list.Sessions[i]
				break
			}
		}
		require.NotNil(t, item, "session should appear in list")
		require.NotNil(t, item.EstimatedCostUsd)
		assert.Equal(t, 0.0, *item.EstimatedCostUsd)
		assert.Equal(t, models.CostCompletenessComplete, item.CostCompleteness)
	})

	t.Run("parent execution rolls up sub-agent cost", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("cost rollup").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Orchestration").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		parent := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("Orchestrator").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		sub := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("SubAgent").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetParentExecutionID(parent.ID).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		seedLLMInteraction(t, client.Client, sess.ID, stg.ID, parent.ID, "parent-model", 100, 30, 130, floatPtr(0.01), 0)
		seedLLMInteraction(t, client.Client, sess.ID, stg.ID, sub.ID, "sub-model", 200, 50, 250, nil, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.InDelta(t, 0.01, *detail.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessPartial, detail.CostCompleteness)

		require.Len(t, detail.Stages[0].Executions, 1)
		orch := detail.Stages[0].Executions[0]
		require.NotNil(t, orch.EstimatedCostUsd)
		assert.InDelta(t, 0.01, *orch.EstimatedCostUsd, 1e-9, "parent should include sub-agent priced cost")
		assert.Equal(t, models.CostCompletenessPartial, orch.CostCompleteness)
		require.NotNil(t, orch.UnpricedInteractionCount)
		assert.Equal(t, 1, *orch.UnpricedInteractionCount)

		require.Len(t, orch.SubAgents, 1)
		require.NotNil(t, orch.SubAgents[0].EstimatedCostUsd)
		assert.Equal(t, 0.0, *orch.SubAgents[0].EstimatedCostUsd)
		assert.Equal(t, models.CostCompletenessNone, orch.SubAgents[0].CostCompleteness)
	})

	t.Run("disabled estimation omits cost fields", func(t *testing.T) {
		disabled := setupTestSessionService(t, client.Client)
		disabled.SetCostEstimationEnabled(false)

		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-disabled")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "priced-model", 100, 50, 150, floatPtr(0.05), 0)

		detail, err := disabled.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.False(t, detail.CostEstimationEnabled)
		assert.Nil(t, detail.EstimatedCostUsd)
		assert.Empty(t, detail.CostCompleteness)
		assert.Nil(t, detail.UnpricedInteractionCount)
		require.Len(t, detail.Stages[0].Executions, 1)
		assert.Nil(t, detail.Stages[0].Executions[0].EstimatedCostUsd)

		summary, err := disabled.GetSessionSummary(ctx, sessionID)
		require.NoError(t, err)
		assert.False(t, summary.CostEstimationEnabled)
		assert.Nil(t, summary.EstimatedCostUsd)
		assert.Empty(t, summary.CostCompleteness)

		list, err := disabled.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.False(t, list.CostEstimationEnabled)
		for _, s := range list.Sessions {
			if s.ID == sessionID {
				assert.Nil(t, s.EstimatedCostUsd)
				assert.Empty(t, s.CostCompleteness)
				return
			}
		}
		t.Fatal("session not found in list")
	})

	t.Run("list aggregates cost sum and completeness", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-list")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "m1", 100, 50, 150, floatPtr(0.02), 0)
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "m2", 50, 25, 75, floatPtr(0.03), 0)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.True(t, list.CostEstimationEnabled)

		for _, s := range list.Sessions {
			if s.ID == sessionID {
				require.NotNil(t, s.EstimatedCostUsd)
				assert.InDelta(t, 0.05, *s.EstimatedCostUsd, 1e-9)
				assert.Equal(t, models.CostCompletenessComplete, s.CostCompleteness)
				return
			}
		}
		t.Fatal("session not found in list")
	})

	t.Run("zero-token rows excluded from completeness denominator", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-zero-tokens")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "priced-model", 100, 50, 150, floatPtr(0.01), 0)
		// Failed/empty call: no tokens, null cost — must not make completeness partial.
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "empty-call", 0, 0, 0, nil, 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.InDelta(t, 0.01, *detail.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessComplete, detail.CostCompleteness)
		require.NotNil(t, detail.UnpricedInteractionCount)
		assert.Equal(t, 0, *detail.UnpricedInteractionCount)
	})

	t.Run("thinking-tokens-only row counts as token-bearing", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-thinking")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "thinking-model", 0, 0, 0, nil, 40)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		assert.Equal(t, models.CostCompletenessNone, detail.CostCompleteness)
		require.NotNil(t, detail.UnpricedInteractionCount)
		assert.Equal(t, 1, *detail.UnpricedInteractionCount)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		for _, s := range list.Sessions {
			if s.ID == sessionID {
				assert.Equal(t, models.CostCompletenessNone, s.CostCompleteness)
				require.NotNil(t, s.EstimatedCostUsd)
				assert.Equal(t, 0.0, *s.EstimatedCostUsd)
				return
			}
		}
		t.Fatal("session not found in list")
	})

	t.Run("cache-tokens-only row counts as token-bearing", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			read   int
			create int
		}{
			{name: "cache read", read: 40},
			{name: "cache create", create: 25},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-cache-"+tc.name)
				create := client.Client.LLMInteraction.Create().
					SetID(uuid.New().String()).
					SetSessionID(sessionID).
					SetStageID(stageID).
					SetExecutionID(execID).
					SetInteractionType(llminteraction.InteractionTypeIteration).
					SetModelName("cache-model").
					SetLlmRequest(map[string]any{}).
					SetLlmResponse(map[string]any{}).
					SetInputTokens(0).
					SetOutputTokens(0).
					SetTotalTokens(0)
				if tc.read > 0 {
					create = create.SetCacheReadTokens(tc.read)
				}
				if tc.create > 0 {
					create = create.SetCacheCreationTokens(tc.create)
				}
				create.SaveX(ctx)

				detail, err := service.GetSessionDetail(ctx, sessionID)
				require.NoError(t, err)
				assert.Equal(t, int64(0), detail.InputTokens)
				assert.Equal(t, int64(0), detail.OutputTokens)
				assert.Equal(t, int64(0), detail.TotalTokens)
				assert.Equal(t, models.CostCompletenessNone, detail.CostCompleteness)
				require.NotNil(t, detail.UnpricedInteractionCount)
				assert.Equal(t, 1, *detail.UnpricedInteractionCount)
				require.Len(t, detail.Stages, 1)
				require.Len(t, detail.Stages[0].Executions, 1)
				eo := detail.Stages[0].Executions[0]
				assert.Equal(t, int64(0), eo.InputTokens)
				assert.Equal(t, int64(0), eo.TotalTokens)
				assert.Equal(t, models.CostCompletenessNone, eo.CostCompleteness)

				list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
					Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
				})
				require.NoError(t, err)
				for _, s := range list.Sessions {
					if s.ID == sessionID {
						assert.Equal(t, int64(0), s.InputTokens)
						assert.Equal(t, int64(0), s.TotalTokens)
						assert.Equal(t, models.CostCompletenessNone, s.CostCompleteness)
						require.NotNil(t, s.EstimatedCostUsd)
						assert.Equal(t, 0.0, *s.EstimatedCostUsd)
						return
					}
				}
				t.Fatal("session not found in list")
			})
		}
	})

	t.Run("list shows partial when some rows unpriced", func(t *testing.T) {
		sessionID, stageID, execID := seedSessionSkeleton(t, client.Client, "cost-list-partial")
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "priced", 100, 50, 150, floatPtr(0.04), 0)
		seedLLMInteraction(t, client.Client, sessionID, stageID, execID, "unpriced", 10, 5, 15, nil, 0)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		for _, s := range list.Sessions {
			if s.ID == sessionID {
				require.NotNil(t, s.EstimatedCostUsd)
				assert.InDelta(t, 0.04, *s.EstimatedCostUsd, 1e-9)
				assert.Equal(t, models.CostCompletenessPartial, s.CostCompleteness)
				return
			}
		}
		t.Fatal("session not found in list")
	})

	t.Run("parent rolls up priced sub-agent cost into complete", func(t *testing.T) {
		now := time.Now()
		started := now.Add(-10 * time.Second)
		completed := now
		sessionID := uuid.New().String()

		sess := client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("cost rollup complete").
			SetAlertType("pod-crash").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		stg := client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageName("Orchestration").
			SetStageIndex(1).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		parent := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("Orchestrator").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		sub := client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(sess.ID).
			SetStageID(stg.ID).
			SetAgentName("SubAgent").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetParentExecutionID(parent.ID).
			SetStatus("completed").
			SetStartedAt(started).
			SetCompletedAt(completed).
			SaveX(ctx)

		seedLLMInteraction(t, client.Client, sess.ID, stg.ID, parent.ID, "parent-model", 100, 30, 130, floatPtr(0.01), 0)
		seedLLMInteraction(t, client.Client, sess.ID, stg.ID, sub.ID, "sub-model", 200, 50, 250, floatPtr(0.02), 0)

		detail, err := service.GetSessionDetail(ctx, sessionID)
		require.NoError(t, err)
		require.NotNil(t, detail.EstimatedCostUsd)
		assert.InDelta(t, 0.03, *detail.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessComplete, detail.CostCompleteness)

		orch := detail.Stages[0].Executions[0]
		require.NotNil(t, orch.EstimatedCostUsd)
		assert.InDelta(t, 0.03, *orch.EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessComplete, orch.CostCompleteness)
		require.NotNil(t, orch.UnpricedInteractionCount)
		assert.Equal(t, 0, *orch.UnpricedInteractionCount)
		require.Len(t, orch.SubAgents, 1)
		require.NotNil(t, orch.SubAgents[0].EstimatedCostUsd)
		assert.InDelta(t, 0.02, *orch.SubAgents[0].EstimatedCostUsd, 1e-9)
		assert.Equal(t, models.CostCompletenessComplete, orch.SubAgents[0].CostCompleteness)
	})
}

func seedSessionSkeleton(t *testing.T, client *ent.Client, alertData string) (sessionID, stageID, execID string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	started := now.Add(-5 * time.Second)
	completed := now
	sessionID = uuid.New().String()

	sess := client.AlertSession.Create().
		SetID(sessionID).
		SetAlertData(alertData).
		SetAlertType("pod-crash").
		SetChainID("k8s-analysis").
		SetAgentType("kubernetes").
		SetStatus(alertsession.StatusCompleted).
		SetStartedAt(started).
		SetCompletedAt(completed).
		SaveX(ctx)

	stg := client.Stage.Create().
		SetID(uuid.New().String()).
		SetSessionID(sess.ID).
		SetStageName("analysis").
		SetStageIndex(1).
		SetExpectedAgentCount(1).
		SetStatus(stage.StatusCompleted).
		SetStartedAt(started).
		SetCompletedAt(completed).
		SaveX(ctx)

	exec := client.AgentExecution.Create().
		SetID(uuid.New().String()).
		SetSessionID(sess.ID).
		SetStageID(stg.ID).
		SetAgentName("TestAgent").
		SetAgentIndex(1).
		SetLlmBackend(string(config.LLMBackendLangChain)).
		SetStartedAt(started).
		SetStatus("completed").
		SaveX(ctx)

	return sess.ID, stg.ID, exec.ID
}

func seedLLMInteraction(
	t *testing.T,
	client *ent.Client,
	sessionID, stageID, execID, modelName string,
	inputTokens, outputTokens, totalTokens int,
	costUSD *float64,
	thinkingTokens int,
) {
	t.Helper()
	create := client.LLMInteraction.Create().
		SetID(uuid.New().String()).
		SetSessionID(sessionID).
		SetStageID(stageID).
		SetExecutionID(execID).
		SetInteractionType(llminteraction.InteractionTypeIteration).
		SetModelName(modelName).
		SetLlmRequest(map[string]interface{}{}).
		SetLlmResponse(map[string]interface{}{}).
		SetInputTokens(inputTokens).
		SetOutputTokens(outputTokens).
		SetTotalTokens(totalTokens)
	if costUSD != nil {
		create = create.SetEstimatedCostUsd(*costUSD)
	}
	if thinkingTokens > 0 {
		create = create.SetThinkingTokens(thinkingTokens)
	}
	create.SaveX(context.Background())
}

func floatPtr(v float64) *float64 { return &v }

func TestSessionService_GetActiveSessions(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Create sessions in various states.
	mkSession := func(status alertsession.Status) string {
		id := uuid.New().String()
		builder := client.AlertSession.Create().
			SetID(id).
			SetAlertData("data").
			SetAlertType("test").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(status)
		if status == alertsession.StatusInProgress {
			builder = builder.SetStartedAt(time.Now())
		}
		builder.SaveX(ctx)
		return id
	}

	pendingID := mkSession(alertsession.StatusPending)
	activeID := mkSession(alertsession.StatusInProgress)
	mkSession(alertsession.StatusCompleted) // should not appear

	result, err := service.GetActiveSessions(ctx)
	require.NoError(t, err)

	// Active list should contain the in_progress session.
	require.Len(t, result.Active, 1)
	assert.Equal(t, activeID, result.Active[0].ID)
	assert.Equal(t, "in_progress", result.Active[0].Status)

	// Queued list should contain the pending session.
	require.Len(t, result.Queued, 1)
	assert.Equal(t, pendingID, result.Queued[0].ID)
	assert.Equal(t, "pending", result.Queued[0].Status)
	assert.Equal(t, 1, result.Queued[0].QueuePosition)
}

func TestParseLLMListTokenSums(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    llmListTokenSums
		wantErr bool
	}{
		{name: "empty", raw: "", want: llmListTokenSums{}},
		{name: "null", raw: "null", want: llmListTokenSums{}},
		{
			name: "sums",
			raw:  `{"count":2,"input":150,"output":30,"total":280,"thinking":35,"cache_read":55,"cache_creation":10,"cost":1.5,"token_bearing":2,"priced":1}`,
			want: llmListTokenSums{
				Count: 2, Input: 150, Output: 30, Total: 280,
				Thinking: 35, CacheRead: 55, CacheCreation: 10,
				Cost: 1.5, TokenBearing: 2, Priced: 1,
			},
		},
		{name: "invalid", raw: `{`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseLLMListTokenSums([]byte(tt.raw))
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "failed to parse session list token sums")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSessionService_ListSessionsForDashboard(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Seed 3 sessions with different alert types and token profiles.
	idA := seedDashboardSession(t, client.Client, "Alpha data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	time.Sleep(10 * time.Millisecond) // ensure distinct created_at
	idB := seedDashboardSession(t, client.Client, "Beta data", "oom-kill", "k8s-analysis", 200, 100, 300, 1)
	time.Sleep(10 * time.Millisecond)
	idC := seedDashboardSession(t, client.Client, "Charlie data", "pod-crash", "test-chain", 150, 75, 225, 2)

	t.Run("returns all sessions with default params", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.Equal(t, 3, result.Pagination.TotalItems)
		assert.Equal(t, 1, result.Pagination.TotalPages)
		require.Len(t, result.Sessions, 3)

		// Default sort is created_at desc: C first, A last.
		assert.Equal(t, idC, result.Sessions[0].ID)
		assert.Equal(t, idA, result.Sessions[2].ID)
	})

	t.Run("pagination", func(t *testing.T) {
		p1, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 2, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.Len(t, p1.Sessions, 2)
		assert.Equal(t, 3, p1.Pagination.TotalItems)
		assert.Equal(t, 2, p1.Pagination.TotalPages)

		p2, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 2, PageSize: 2, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.Len(t, p2.Sessions, 1)

		// All 3 IDs across both pages.
		ids := map[string]bool{}
		for _, s := range p1.Sessions {
			ids[s.ID] = true
		}
		for _, s := range p2.Sessions {
			ids[s.ID] = true
		}
		assert.True(t, ids[idA] && ids[idB] && ids[idC])
	})

	t.Run("status filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Status: "completed",
		})
		require.NoError(t, err)
		assert.Equal(t, 3, result.Pagination.TotalItems)

		result, err = service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Status: "pending",
		})
		require.NoError(t, err)
		assert.Empty(t, result.Sessions)
	})

	t.Run("alert type filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			AlertType: "pod-crash",
		})
		require.NoError(t, err)
		assert.Equal(t, 2, result.Pagination.TotalItems) // A and C
	})

	t.Run("chain ID filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			ChainID: "test-chain",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idC, result.Sessions[0].ID)
	})

	t.Run("search filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Search: "Alpha",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idA, result.Sessions[0].ID)
		assert.False(t, result.Sessions[0].MatchedInContent, "session-level match should not flag matched_in_content")
	})

	t.Run("sorting asc", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "asc",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 3)
		assert.Equal(t, idA, result.Sessions[0].ID)
		assert.Equal(t, idC, result.Sessions[2].ID)
	})

	t.Run("duration sort", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "duration", SortOrder: "desc",
		})
		require.NoError(t, err)
		assert.Len(t, result.Sessions, 3)
	})

	t.Run("aggregate stats are correct", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		// Find session B by ID and verify its stats.
		for _, s := range result.Sessions {
			if s.ID == idB {
				assert.Equal(t, 1, s.LLMInteractionCount)
				assert.Equal(t, 1, s.MCPInteractionCount)
				assert.Equal(t, int64(200), s.InputTokens)
				assert.Equal(t, int64(100), s.OutputTokens)
				assert.Equal(t, int64(300), s.TotalTokens)
				assert.Equal(t, int64(0), s.ThinkingTokens)
				assert.Equal(t, int64(0), s.CacheReadTokens)
				assert.Equal(t, int64(0), s.CacheCreationTokens)
				assert.Equal(t, 1, s.TotalStages)
				assert.Equal(t, 1, s.CompletedStages)
				assert.Equal(t, false, s.HasParallelStages)
				assert.Equal(t, false, s.HasSubAgents)
				assert.Equal(t, false, s.HasActionStages)
				return
			}
		}
		t.Fatal("session B not found in list")
	})

	t.Run("session with no llm interactions has zero token sums", func(t *testing.T) {
		sessionID := uuid.New().String()
		client.AlertSession.Create().
			SetID(sessionID).
			SetAlertData("no llm rows").
			SetAlertType("test").
			SetChainID("k8s-analysis").
			SetAgentType("kubernetes").
			SetStatus(alertsession.StatusCompleted).
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc", Search: "no llm rows",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		item := result.Sessions[0]
		assert.Equal(t, sessionID, item.ID)
		assert.Equal(t, 0, item.LLMInteractionCount)
		assert.Equal(t, int64(0), item.InputTokens)
		assert.Equal(t, int64(0), item.OutputTokens)
		assert.Equal(t, int64(0), item.TotalTokens)
		assert.Equal(t, int64(0), item.ThinkingTokens)
		assert.Equal(t, int64(0), item.CacheReadTokens)
		assert.Equal(t, int64(0), item.CacheCreationTokens)
	})

	t.Run("has_sub_agents flag", func(t *testing.T) {
		// Create a session with an orchestrator execution that has a sub-agent.
		orchSessionID := seedDashboardSession(t, client.Client,
			"Orch data", "orchestrator", "orch-chain", 100, 50, 150, 0)

		// Find the execution created by seedDashboardSession.
		orchExecs := client.AgentExecution.Query().
			Where(agentexecution.SessionID(orchSessionID)).
			AllX(ctx)
		require.Len(t, orchExecs, 1)
		parentExecID := orchExecs[0].ID

		// Look up the stage ID from the parent execution.
		orchStages := client.Stage.Query().
			Where(stage.SessionID(orchSessionID)).
			AllX(ctx)
		require.Len(t, orchStages, 1)
		stageID := orchStages[0].ID

		// Create a sub-agent execution with parent_execution_id set.
		client.AgentExecution.Create().
			SetID(uuid.New().String()).
			SetSessionID(orchSessionID).
			SetStageID(stageID).
			SetAgentName("SubAgent").
			SetAgentIndex(1).
			SetLlmBackend(string(config.LLMBackendLangChain)).
			SetStartedAt(time.Now()).
			SetStatus("completed").
			SetParentExecutionID(parentExecID).
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		for _, s := range result.Sessions {
			if s.ID == orchSessionID {
				assert.True(t, s.HasSubAgents, "session with sub-agent execution should have HasSubAgents=true")
			} else {
				assert.False(t, s.HasSubAgents, "session %s without sub-agents should have HasSubAgents=false", s.ID)
			}
		}
	})

	t.Run("has_action_stages flag", func(t *testing.T) {
		actionSessionID := seedDashboardSession(t, client.Client,
			"Action data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)

		// Add an action stage with actions_executed=true to this session.
		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(actionSessionID).
			SetStageName("Remediation").
			SetStageIndex(2).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(true).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		var found bool
		for _, s := range result.Sessions {
			if s.ID == actionSessionID {
				assert.True(t, s.HasActionStages, "session with action stage should have HasActionStages=true")
				require.NotNil(t, s.ActionsExecuted)
				assert.True(t, *s.ActionsExecuted)
				found = true
				break
			}
		}
		require.True(t, found, "actionSessionID should appear in dashboard list")
	})

	t.Run("has_action_stages true when actions_executed is false", func(t *testing.T) {
		noActSessionID := seedDashboardSession(t, client.Client,
			"No action exec data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(noActSessionID).
			SetStageName("Remediation").
			SetStageIndex(2).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(false).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		for _, s := range result.Sessions {
			if s.ID == noActSessionID {
				assert.True(t, s.HasActionStages, "action stage with actions_executed=false should have HasActionStages=true")
				require.NotNil(t, s.ActionsExecuted)
				assert.False(t, *s.ActionsExecuted)
				return
			}
		}
		t.Fatal("noActSessionID should appear in dashboard list")
	})

	t.Run("actions_executed true when any action stage took actions", func(t *testing.T) {
		multiActID := seedDashboardSession(t, client.Client,
			"Multi action data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(multiActID).
			SetStageName("Remediation 1").
			SetStageIndex(2).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(false).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SaveX(ctx)

		client.Stage.Create().
			SetID(uuid.New().String()).
			SetSessionID(multiActID).
			SetStageName("Remediation 2").
			SetStageIndex(3).
			SetStageType(stage.StageTypeAction).
			SetActionsExecuted(true).
			SetExpectedAgentCount(1).
			SetStatus(stage.StatusCompleted).
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		for _, s := range result.Sessions {
			if s.ID == multiActID {
				assert.True(t, s.HasActionStages)
				require.NotNil(t, s.ActionsExecuted)
				assert.True(t, *s.ActionsExecuted, "should be true when any action stage took actions")
				return
			}
		}
		t.Fatal("multiActID should appear in dashboard list")
	})

	t.Run("provider_fallback_count", func(t *testing.T) {
		fbSessionID := seedDashboardSession(t, client.Client,
			"Fallback data", "pod-crash", "test-chain", 100, 50, 150, 0)

		// Look up the execution to attach timeline events.
		fbExecs := client.AgentExecution.Query().
			Where(agentexecution.SessionID(fbSessionID)).
			AllX(ctx)
		require.Len(t, fbExecs, 1)
		execID := fbExecs[0].ID

		fbStages := client.Stage.Query().
			Where(stage.SessionID(fbSessionID)).
			AllX(ctx)
		require.Len(t, fbStages, 1)
		stageID := fbStages[0].ID

		// Create 2 provider_fallback timeline events.
		for i := 0; i < 2; i++ {
			client.TimelineEvent.Create().
				SetID(uuid.New().String()).
				SetSessionID(fbSessionID).
				SetStageID(stageID).
				SetExecutionID(execID).
				SetSequenceNumber(100 + i).
				SetEventType(timelineevent.EventTypeProviderFallback).
				SetStatus(timelineevent.StatusCompleted).
				SetContent(fmt.Sprintf("Provider fallback: openai → anthropic (attempt %d)", i+1)).
				SetMetadata(map[string]interface{}{
					"original_provider": "openai",
					"fallback_provider": "anthropic",
					"attempt":           i + 1,
				}).
				SaveX(ctx)
		}

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)

		for _, s := range result.Sessions {
			if s.ID == fbSessionID {
				assert.Equal(t, 2, s.ProviderFallbackCount)
			} else {
				assert.Equal(t, 0, s.ProviderFallbackCount,
					"session %s should have zero fallbacks", s.ID)
			}
		}
	})
}

func TestSessionService_ListSessionsForDashboard_ReviewFilters(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Seed 3 sessions; set review_status directly since dashboard seeds are completed.
	idA := seedDashboardSession(t, client.Client, "Alpha", "pod-crash", "k8s-analysis", 10, 5, 15, 0)
	time.Sleep(10 * time.Millisecond)
	idB := seedDashboardSession(t, client.Client, "Beta", "oom-kill", "k8s-analysis", 20, 10, 30, 0)
	time.Sleep(10 * time.Millisecond)
	idC := seedDashboardSession(t, client.Client, "Charlie", "pod-crash", "k8s-analysis", 30, 15, 45, 0)

	// A = needs_review, B = in_progress (alice), C = reviewed (bob).
	client.AlertSession.UpdateOneID(idA).
		SetReviewStatus(alertsession.ReviewStatusNeedsReview).
		ExecX(ctx)
	client.AlertSession.UpdateOneID(idB).
		SetReviewStatus(alertsession.ReviewStatusInProgress).
		SetAssignee("alice@test.com").
		SetAssignedAt(time.Now()).
		ExecX(ctx)
	client.AlertSession.UpdateOneID(idC).
		SetReviewStatus(alertsession.ReviewStatusReviewed).
		SetAssignee("bob@test.com").
		SetAssignedAt(time.Now()).
		SetReviewedAt(time.Now()).
		SetQualityRating(alertsession.QualityRatingAccurate).
		SetActionTaken("applied runbook fix").
		SetInvestigationFeedback("root cause was correct").
		ExecX(ctx)

	t.Run("single review_status filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			ReviewStatus: "needs_review",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idA, result.Sessions[0].ID)
		require.NotNil(t, result.Sessions[0].ReviewStatus)
		assert.Equal(t, "needs_review", *result.Sessions[0].ReviewStatus)
	})

	t.Run("multi-value review_status filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			ReviewStatus: "needs_review,in_progress",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 2)
		ids := map[string]bool{result.Sessions[0].ID: true, result.Sessions[1].ID: true}
		assert.True(t, ids[idA] && ids[idB])
	})

	t.Run("assignee filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Assignee: "alice@test.com",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idB, result.Sessions[0].ID)
		require.NotNil(t, result.Sessions[0].Assignee)
		assert.Equal(t, "alice@test.com", *result.Sessions[0].Assignee)
	})

	t.Run("combined review_status and assignee filter", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			ReviewStatus: "reviewed",
			Assignee:     "bob@test.com",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		s := result.Sessions[0]
		assert.Equal(t, idC, s.ID)
		require.NotNil(t, s.QualityRating)
		assert.Equal(t, "accurate", *s.QualityRating)
		require.NotNil(t, s.ActionTaken)
		assert.Equal(t, "applied runbook fix", *s.ActionTaken)
		require.NotNil(t, s.InvestigationFeedback)
		assert.Equal(t, "root cause was correct", *s.InvestigationFeedback)
	})

	t.Run("no match returns empty", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Assignee: "nobody@test.com",
		})
		require.NoError(t, err)
		assert.Empty(t, result.Sessions)
	})
}

func TestSessionService_ListSessionsForDashboard_TimelineSearch(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	sessionID := seedDashboardSession(t, client.Client,
		"generic alert data", "pod-crash", "k8s-analysis", 10, 5, 15, 0)

	execs := client.AgentExecution.Query().
		Where(agentexecution.SessionID(sessionID)).
		AllX(ctx)
	require.Len(t, execs, 1)
	stages := client.Stage.Query().
		Where(stage.SessionID(sessionID)).
		AllX(ctx)
	require.Len(t, stages, 1)

	client.TimelineEvent.Create().
		SetID(uuid.New().String()).
		SetSessionID(sessionID).
		SetStageID(stages[0].ID).
		SetExecutionID(execs[0].ID).
		SetSequenceNumber(1).
		SetEventType(timelineevent.EventTypeLlmResponse).
		SetStatus(timelineevent.StatusCompleted).
		SetContent("The investigation found a xK9UniqueTimelineTerm in the cluster logs").
		SaveX(ctx)

	t.Run("search matches timeline event content", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "xK9UniqueTimelineTerm",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, sessionID, result.Sessions[0].ID)
		assert.True(t, result.Sessions[0].MatchedInContent, "timeline content match should flag matched_in_content")
	})

	t.Run("session-level match does not flag matched_in_content", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "generic alert",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, sessionID, result.Sessions[0].ID)
		assert.False(t, result.Sessions[0].MatchedInContent, "session-field match should not flag matched_in_content")
	})

	t.Run("no match returns empty", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "zzzNonExistentTerm999",
		})
		require.NoError(t, err)
		assert.Empty(t, result.Sessions)
	})

	t.Run("multiple timeline events do not duplicate session", func(t *testing.T) {
		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(sessionID).
			SetStageID(stages[0].ID).
			SetExecutionID(execs[0].ID).
			SetSequenceNumber(2).
			SetEventType(timelineevent.EventTypeLlmThinking).
			SetStatus(timelineevent.StatusCompleted).
			SetContent("Another entry mentioning xK9UniqueTimelineTerm for verification").
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "xK9UniqueTimelineTerm",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1, "EXISTS should prevent duplicate rows when multiple events match")
		assert.Equal(t, 1, result.Pagination.TotalItems)
	})

	t.Run("term in both alert_data and timeline flags matched_in_content", func(t *testing.T) {
		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(sessionID).
			SetStageID(stages[0].ID).
			SetExecutionID(execs[0].ID).
			SetSequenceNumber(3).
			SetEventType(timelineevent.EventTypeLlmResponse).
			SetStatus(timelineevent.StatusCompleted).
			SetContent("This event contains generic alert information").
			SaveX(ctx)

		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "generic alert",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.True(t, result.Sessions[0].MatchedInContent,
			"when term matches both session fields and timeline, matched_in_content should be true")
	})

	t.Run("final_analysis match does not flag matched_in_content", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "Investigation result",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, sessionID, result.Sessions[0].ID)
		assert.False(t, result.Sessions[0].MatchedInContent,
			"final_analysis match should not flag matched_in_content")
	})
}

func TestSessionService_ListSessionsForDashboard_MixedSearchSources(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	sessionFieldMatch := seedDashboardSession(t, client.Client,
		"zQ7MixedSearchToken data", "pod-crash", "k8s-analysis", 10, 5, 15, 0)
	time.Sleep(10 * time.Millisecond)

	timelineOnlyMatch := seedDashboardSession(t, client.Client,
		"unrelated alert data", "oom-kill", "k8s-analysis", 10, 5, 15, 0)

	execs := client.AgentExecution.Query().
		Where(agentexecution.SessionID(timelineOnlyMatch)).
		AllX(ctx)
	stages := client.Stage.Query().
		Where(stage.SessionID(timelineOnlyMatch)).
		AllX(ctx)

	client.TimelineEvent.Create().
		SetID(uuid.New().String()).
		SetSessionID(timelineOnlyMatch).
		SetStageID(stages[0].ID).
		SetExecutionID(execs[0].ID).
		SetSequenceNumber(1).
		SetEventType(timelineevent.EventTypeLlmResponse).
		SetStatus(timelineevent.StatusCompleted).
		SetContent("Found zQ7MixedSearchToken in the cluster logs").
		SaveX(ctx)

	t.Run("total count includes both match sources", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
			Search: "zQ7MixedSearchToken",
		})
		require.NoError(t, err)
		assert.Equal(t, 2, result.Pagination.TotalItems)
		require.Len(t, result.Sessions, 2)

		byID := map[string]models.DashboardSessionItem{}
		for _, s := range result.Sessions {
			byID[s.ID] = s
		}
		assert.False(t, byID[sessionFieldMatch].MatchedInContent,
			"session-field-only match should not flag matched_in_content")
		assert.True(t, byID[timelineOnlyMatch].MatchedInContent,
			"timeline-only match should flag matched_in_content")
	})

	t.Run("paginated mixed results have correct page counts", func(t *testing.T) {
		p1, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 1, SortBy: "created_at", SortOrder: "desc",
			Search: "zQ7MixedSearchToken",
		})
		require.NoError(t, err)
		assert.Len(t, p1.Sessions, 1)
		assert.Equal(t, 2, p1.Pagination.TotalItems)
		assert.Equal(t, 2, p1.Pagination.TotalPages)
	})
}

func TestSessionService_ListSessionsForDashboard_LabelFilter(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := t.Context()

	idPage := seedDashboardSession(t, client.Client, "page-only", "pod-crash", "k8s-analysis", 10, 5, 15, 0)
	time.Sleep(10 * time.Millisecond)
	idMulti := seedDashboardSession(t, client.Client, "multi", "oom-kill", "k8s-analysis", 20, 10, 30, 0)
	time.Sleep(10 * time.Millisecond)
	idEmpty := seedDashboardSession(t, client.Client, "empty-labels", "pod-crash", "k8s-analysis", 30, 15, 45, 0)
	time.Sleep(10 * time.Millisecond)
	idNull := seedDashboardSession(t, client.Client, "null-labels", "pod-crash", "k8s-analysis", 40, 20, 60, 0)

	client.AlertSession.UpdateOneID(idPage).SetLabels([]string{"page"}).ExecX(ctx)
	client.AlertSession.UpdateOneID(idMulti).SetLabels([]string{"watch", "page"}).ExecX(ctx)
	client.AlertSession.UpdateOneID(idEmpty).SetLabels([]string{}).ExecX(ctx)

	listParams := models.DashboardListParams{
		Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
	}

	t.Run("contains match includes single and multi arrays", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "page",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 2)
		assert.Equal(t, 2, result.Pagination.TotalItems)
		ids := map[string]bool{result.Sessions[0].ID: true, result.Sessions[1].ID: true}
		assert.True(t, ids[idPage] && ids[idMulti])
	})

	t.Run("null and empty arrays are excluded", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "page",
		})
		require.NoError(t, err)
		for _, s := range result.Sessions {
			assert.NotEqual(t, idEmpty, s.ID)
			assert.NotEqual(t, idNull, s.ID)
		}
	})

	t.Run("match is case-sensitive", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "Page",
		})
		require.NoError(t, err)
		assert.Empty(t, result.Sessions)
	})

	t.Run("combined with alert_type", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label:     "page",
			AlertType: "oom-kill",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idMulti, result.Sessions[0].ID)
	})

	t.Run("unknown token returns empty", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "noise",
		})
		require.NoError(t, err)
		assert.Empty(t, result.Sessions)
		assert.Equal(t, 0, result.Pagination.TotalItems)
	})

	t.Run("comma-separated labels match any selected token", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "watch,noise",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idMulti, result.Sessions[0].ID)
	})

	t.Run("comma-separated labels are OR not AND", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
			Label: "page,watch",
		})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 2)
		assert.Equal(t, 2, result.Pagination.TotalItems)
		ids := map[string]bool{result.Sessions[0].ID: true, result.Sessions[1].ID: true}
		assert.True(t, ids[idPage] && ids[idMulti])
	})

	t.Run("list json null vs empty vs populated", func(t *testing.T) {
		result, err := service.ListSessionsForDashboard(ctx, listParams)
		require.NoError(t, err)

		byID := make(map[string]models.DashboardSessionItem, len(result.Sessions))
		for _, s := range result.Sessions {
			byID[s.ID] = s
		}

		require.Contains(t, byID, idNull)
		assert.Nil(t, byID[idNull].Labels)
		rawNull, err := json.Marshal(byID[idNull])
		require.NoError(t, err)
		assert.Contains(t, string(rawNull), `"labels":null`)

		require.Contains(t, byID, idEmpty)
		require.NotNil(t, byID[idEmpty].Labels)
		assert.Empty(t, byID[idEmpty].Labels)
		rawEmpty, err := json.Marshal(byID[idEmpty])
		require.NoError(t, err)
		assert.Contains(t, string(rawEmpty), `"labels":[]`)

		require.Contains(t, byID, idPage)
		assert.Equal(t, []string{"page"}, byID[idPage].Labels)
		rawPage, err := json.Marshal(byID[idPage])
		require.NoError(t, err)
		assert.Contains(t, string(rawPage), `"labels":["page"]`)
	})
}

func TestSessionService_ListSessionsForDashboard_LabelScope(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := t.Context()

	idPage := seedDashboardSession(t, client.Client, "page-only", "pod-crash", "k8s-analysis", 10, 5, 15, 0)
	idWatch := seedDashboardSession(t, client.Client, "watch-only", "oom-kill", "k8s-analysis", 20, 10, 30, 0)
	idEmpty := seedDashboardSession(t, client.Client, "empty-labels", "pod-crash", "k8s-analysis", 30, 15, 45, 0)
	idNull := seedDashboardSession(t, client.Client, "null-labels", "pod-crash", "k8s-analysis", 40, 20, 60, 0)
	idFailed := seedDashboardSession(t, client.Client, "failed-page", "pod-crash", "k8s-analysis", 50, 25, 75, 0)
	idReviewed := seedDashboardSession(t, client.Client, "reviewed-page", "pod-crash", "k8s-analysis", 60, 30, 90, 0)

	needsReview := alertsession.ReviewStatusNeedsReview
	reviewed := alertsession.ReviewStatusReviewed
	client.AlertSession.UpdateOneID(idPage).SetLabels([]string{"page"}).SetReviewStatus(needsReview).ExecX(ctx)
	client.AlertSession.UpdateOneID(idWatch).SetLabels([]string{"watch"}).SetReviewStatus(needsReview).ExecX(ctx)
	client.AlertSession.UpdateOneID(idEmpty).SetLabels([]string{}).SetReviewStatus(needsReview).ExecX(ctx)
	client.AlertSession.UpdateOneID(idNull).SetReviewStatus(needsReview).ExecX(ctx)
	client.AlertSession.UpdateOneID(idFailed).
		SetLabels([]string{"page"}).
		SetStatus(alertsession.StatusFailed).
		SetReviewStatus(needsReview).
		ExecX(ctx)
	client.AlertSession.UpdateOneID(idReviewed).
		SetLabels([]string{"page"}).
		SetReviewStatus(reviewed).
		ExecX(ctx)

	base := models.DashboardListParams{Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc"}

	idsOf := func(t *testing.T, result *models.DashboardListResponse) map[string]bool {
		t.Helper()
		ids := make(map[string]bool, len(result.Sessions))
		for _, s := range result.Sessions {
			ids[s.ID] = true
		}
		return ids
	}

	t.Run("none matches null and empty", func(t *testing.T) {
		params := base
		params.LabelScope = models.LabelScopeNone
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		ids := idsOf(t, result)
		assert.Equal(t, map[string]bool{idEmpty: true, idNull: true}, ids)
		assert.Equal(t, 2, result.Pagination.TotalItems)
	})

	t.Run("any matches non-empty labels", func(t *testing.T) {
		params := base
		params.LabelScope = models.LabelScopeAny
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		ids := idsOf(t, result)
		assert.Equal(t, map[string]bool{idPage: true, idWatch: true, idFailed: true, idReviewed: true}, ids)
		assert.Equal(t, 4, result.Pagination.TotalItems)
	})

	t.Run("names or none includes unlabeled", func(t *testing.T) {
		params := base
		params.Label = "page"
		params.LabelScope = models.LabelScopeNamesOrNone
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		ids := idsOf(t, result)
		assert.Equal(t, map[string]bool{idPage: true, idEmpty: true, idNull: true, idFailed: true, idReviewed: true}, ids)
		assert.False(t, ids[idWatch])
		assert.Equal(t, 5, result.Pagination.TotalItems)
	})

	t.Run("label without scope still excludes unlabeled", func(t *testing.T) {
		params := base
		params.Label = "page"
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		ids := idsOf(t, result)
		assert.Equal(t, map[string]bool{idPage: true, idFailed: true, idReviewed: true}, ids)
		assert.False(t, ids[idEmpty])
		assert.False(t, ids[idNull])
	})

	t.Run("completed needs_review and label", func(t *testing.T) {
		params := base
		params.Status = string(alertsession.StatusCompleted)
		params.ReviewStatus = string(alertsession.ReviewStatusNeedsReview)
		params.Label = "page"
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, idPage, result.Sessions[0].ID)
		assert.Equal(t, 1, result.Pagination.TotalItems)
	})

	t.Run("any total counts past the page", func(t *testing.T) {
		params := base
		params.LabelScope = models.LabelScopeAny
		params.PageSize = 1
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, 4, result.Pagination.TotalItems)
	})

	t.Run("completed needs_review and none", func(t *testing.T) {
		params := base
		params.Status = string(alertsession.StatusCompleted)
		params.ReviewStatus = string(alertsession.ReviewStatusNeedsReview)
		params.LabelScope = models.LabelScopeNone
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{idEmpty: true, idNull: true}, idsOf(t, result))
		assert.Equal(t, 2, result.Pagination.TotalItems)
	})

	t.Run("completed_at desc puts the newest first and nulls last", func(t *testing.T) {
		client.AlertSession.UpdateOneID(idWatch).SetCompletedAt(time.Now().Add(time.Hour)).ExecX(ctx)
		client.AlertSession.UpdateOneID(idNull).ClearCompletedAt().ExecX(ctx)
		params := base
		params.SortBy = "completed_at"
		params.SortOrder = "desc"
		params.PageSize = 100
		result, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		require.NotEmpty(t, result.Sessions)
		assert.Equal(t, idWatch, result.Sessions[0].ID)
		assert.Equal(t, idNull, result.Sessions[len(result.Sessions)-1].ID)
	})

	t.Run("json null and non-array stay unlabeled", func(t *testing.T) {
		const alertType = "label-shape"
		idArray := seedDashboardSession(t, client.Client, "array", alertType, "k8s-analysis", 10, 5, 15, 0)
		idShapeEmpty := seedDashboardSession(t, client.Client, "shape-empty", alertType, "k8s-analysis", 10, 5, 15, 0)
		idJSONNull := seedDashboardSession(t, client.Client, "json-null", alertType, "k8s-analysis", 10, 5, 15, 0)
		idObject := seedDashboardSession(t, client.Client, "object", alertType, "k8s-analysis", 10, 5, 15, 0)
		idScalar := seedDashboardSession(t, client.Client, "scalar", alertType, "k8s-analysis", 10, 5, 15, 0)
		idDeleted := seedDashboardSession(t, client.Client, "deleted", alertType, "k8s-analysis", 10, 5, 15, 0)

		client.AlertSession.UpdateOneID(idArray).SetLabels([]string{"page"}).ExecX(ctx)
		client.AlertSession.UpdateOneID(idShapeEmpty).SetLabels([]string{}).ExecX(ctx)
		client.AlertSession.UpdateOneID(idDeleted).SetLabels([]string{}).SetDeletedAt(time.Now()).ExecX(ctx)
		setRawLabels := func(t *testing.T, id, raw string) {
			t.Helper()
			_, err := client.DB().ExecContext(ctx,
				"UPDATE "+alertsession.Table+" SET "+alertsession.FieldLabels+" = $1::jsonb WHERE "+alertsession.FieldID+" = $2",
				raw, id)
			require.NoError(t, err)
		}
		setRawLabels(t, idJSONNull, "null")
		setRawLabels(t, idObject, `{"nested":true}`)
		setRawLabels(t, idScalar, `"page"`)

		params := base
		params.AlertType = alertType
		params.LabelScope = models.LabelScopeNone
		none, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{
			idShapeEmpty: true, idJSONNull: true, idObject: true, idScalar: true,
		}, idsOf(t, none))
		assert.Equal(t, 4, none.Pagination.TotalItems)

		params.LabelScope = models.LabelScopeAny
		labeled, err := service.ListSessionsForDashboard(ctx, params)
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{idArray: true}, idsOf(t, labeled))
		assert.Equal(t, 1, labeled.Pagination.TotalItems)
	})
}

// seedTypedStage adds a completed stage of the given type to a session and returns its ID.
func seedTypedStage(t *testing.T, client *ent.Client, sessionID, name string, index int, stageType stage.StageType, actionsExecuted *bool) string {
	t.Helper()
	return seedTypedStageWithStatus(t, client, sessionID, name, index, stageType, actionsExecuted, stage.StatusCompleted)
}

func seedTypedStageWithStatus(t *testing.T, client *ent.Client, sessionID, name string, index int, stageType stage.StageType, actionsExecuted *bool, status stage.Status) string {
	t.Helper()
	id := uuid.New().String()
	client.Stage.Create().
		SetID(id).
		SetSessionID(sessionID).
		SetStageName(name).
		SetStageIndex(index).
		SetStageType(stageType).
		SetNillableActionsExecuted(actionsExecuted).
		SetExpectedAgentCount(1).
		SetStatus(status).
		SaveX(context.Background())
	return id
}

// seedFinalAnalysis writes one final_analysis timeline event. parentExecutionID
// marks a sub-agent event, which list-row link extraction ignores.
func seedFinalAnalysis(t *testing.T, client *ent.Client, sessionID, stageID string, parentExecutionID *string, seq int, content string) {
	t.Helper()
	create := client.TimelineEvent.Create().
		SetID(uuid.New().String()).
		SetSessionID(sessionID).
		SetStageID(stageID).
		SetSequenceNumber(seq).
		SetEventType(timelineevent.EventTypeFinalAnalysis).
		SetStatus(timelineevent.StatusCompleted).
		SetContent(content)
	if parentExecutionID != nil {
		create.SetParentExecutionID(*parentExecutionID)
	}
	create.SaveX(context.Background())
}

func TestSessionService_ListSessionsForDashboard_PostInvestigation(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	acted := seedDashboardSession(t, client.Client, "Acted data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	actedTicket := seedTypedStage(t, client.Client, acted, "file-ticket", 2, stage.StageTypePostInvestigation, new(true))
	actedNotify := seedTypedStage(t, client.Client, acted, "notify", 3, stage.StageTypePostInvestigation, new(false))
	parentExec := client.Client.AgentExecution.Query().Where(agentexecution.SessionID(acted)).OnlyX(ctx)
	investigation := client.Client.Stage.Query().
		Where(stage.SessionID(acted), stage.StageTypeEQ(stage.StageTypeInvestigation)).
		OnlyX(ctx)
	// An earlier memo and a sub-agent memo must not win over the latest top-level memo.
	seedFinalAnalysis(t, client.Client, acted, actedTicket, nil, 1, "earlier https://tickets.example/OLD")
	seedFinalAnalysis(t, client.Client, acted, actedTicket, nil, 2,
		"Filed [SANDBOX-1](https://tickets.example/SANDBOX-1). Session: https://tarsy.example/sessions/"+acted)
	seedFinalAnalysis(t, client.Client, acted, actedTicket, &parentExec.ID, 3, "sub-agent https://ignored.example/sub")
	seedFinalAnalysis(t, client.Client, acted, actedNotify, nil, 4,
		"See https://tickets.example/SANDBOX-1 and https://notes.example/n")
	seedFinalAnalysis(t, client.Client, acted, investigation.ID, nil, 5, "investigation https://ignored.example/investigation")

	noAction := seedDashboardSession(t, client.Client, "No action data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	noActionStage := seedTypedStage(t, client.Client, noAction, "file-ticket", 2, stage.StageTypePostInvestigation, new(false))
	seedFinalAnalysis(t, client.Client, noAction, noActionStage, nil, 1, "Already tracked: https://tickets.example/EXISTING.")

	// A failed run leaves actions_executed NULL; it still counts as ran.
	failed := seedDashboardSession(t, client.Client, "Failed run data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	seedTypedStage(t, client.Client, failed, "file-ticket", 2, stage.StageTypePostInvestigation, nil)

	// An in-progress post-investigation stage has no outcome yet.
	running := seedDashboardSession(t, client.Client, "Running data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	seedTypedStageWithStatus(t, client.Client, running, "file-ticket", 2, stage.StageTypePostInvestigation, nil, stage.StatusActive)

	// An action stage that acted is not a post-investigation outcome.
	actionOnly := seedDashboardSession(t, client.Client, "Action only data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	actionStage := seedTypedStage(t, client.Client, actionOnly, "Remediation", 2, stage.StageTypeAction, new(true))
	seedFinalAnalysis(t, client.Client, actionOnly, actionStage, nil, 1, "https://actions.example/ran")

	plain := seedDashboardSession(t, client.Client, "Plain data", "pod-crash", "k8s-analysis", 100, 50, 150, 0)

	list := func(t *testing.T, filter models.PostInvestigationFilter) *models.DashboardListResponse {
		t.Helper()
		result, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc", PostInvestigation: filter,
		})
		require.NoError(t, err)
		return result
	}

	t.Run("list rows carry has_post_investigation, post_investigation_acted and post_investigation_in_progress", func(t *testing.T) {
		want := map[string][3]bool{
			acted:      {true, true, false},
			noAction:   {true, false, false},
			failed:     {true, false, false},
			running:    {true, false, true},
			actionOnly: {false, false, false},
			plain:      {false, false, false},
		}
		result := list(t, "")
		require.Len(t, result.Sessions, len(want))
		for _, s := range result.Sessions {
			w := want[s.ID]
			assert.Equal(t, w[0], s.HasPostInvestigation, "has_post_investigation for %s", s.ID)
			assert.Equal(t, w[1], s.PostInvestigationActed, "post_investigation_acted for %s", s.ID)
			assert.Equal(t, w[2], s.PostInvestigationInProgress, "post_investigation_in_progress for %s", s.ID)
			switch s.ID {
			case acted:
				assert.Equal(t, []string{
					"https://tickets.example/SANDBOX-1",
					"https://tarsy.example/sessions/" + acted,
					"https://notes.example/n",
				}, s.PostInvestigationLinks)
			case noAction:
				assert.Equal(t, []string{"https://tickets.example/EXISTING"}, s.PostInvestigationLinks)
			default:
				assert.Nil(t, s.PostInvestigationLinks, "post_investigation_links for %s", s.ID)
			}
			if s.ID == acted || s.ID == noAction || s.ID == failed {
				assert.False(t, s.HasActionStages, "post-investigation stages are not action stages")
				assert.Nil(t, s.ActionsExecuted)
			}
		}
	})

	tests := []struct {
		filter models.PostInvestigationFilter
		want   []string
	}{
		{models.PostInvestigationActed, []string{acted}},
		{models.PostInvestigationRan, []string{acted, noAction, failed, running}},
		{models.PostInvestigationNone, []string{actionOnly, plain}},
	}
	for _, tt := range tests {
		t.Run("filter "+string(tt.filter), func(t *testing.T) {
			result := list(t, tt.filter)
			ids := make([]string, 0, len(result.Sessions))
			for _, s := range result.Sessions {
				ids = append(ids, s.ID)
			}
			assert.ElementsMatch(t, tt.want, ids)
			assert.Equal(t, len(tt.want), result.Pagination.TotalItems)
		})
	}
}

func TestUnmarshalLabels(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		want []string
	}{
		{name: "nil bytes", in: nil, want: nil},
		{name: "empty bytes", in: []byte{}, want: nil},
		{name: "json null", in: []byte("null"), want: nil},
		{name: "empty array", in: []byte("[]"), want: []string{}},
		{name: "populated", in: []byte(`["page"]`), want: []string{"page"}},
		{name: "invalid json", in: []byte("{"), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := unmarshalLabels(tt.in)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSessionService_GetDistinctLabels(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := t.Context()

	empty, err := service.GetDistinctLabels(ctx)
	require.NoError(t, err)
	require.NotNil(t, empty)
	assert.Empty(t, empty)

	idA := seedDashboardSession(t, client.Client, "a", "type-a", "k8s-analysis", 10, 5, 15, 0)
	idB := seedDashboardSession(t, client.Client, "b", "type-b", "k8s-analysis", 10, 5, 15, 0)
	idEmpty := seedDashboardSession(t, client.Client, "empty", "type-a", "k8s-analysis", 10, 5, 15, 0)
	_ = seedDashboardSession(t, client.Client, "null", "type-a", "k8s-analysis", 10, 5, 15, 0)
	idDeleted := seedDashboardSession(t, client.Client, "deleted", "type-a", "k8s-analysis", 10, 5, 15, 0)

	client.AlertSession.UpdateOneID(idA).SetLabels([]string{"page"}).ExecX(ctx)
	client.AlertSession.UpdateOneID(idB).SetLabels([]string{"action", "page"}).ExecX(ctx)
	client.AlertSession.UpdateOneID(idEmpty).SetLabels([]string{}).ExecX(ctx)
	client.AlertSession.UpdateOneID(idDeleted).
		SetLabels([]string{"noise"}).
		SetDeletedAt(time.Now()).
		ExecX(ctx)

	labels, err := service.GetDistinctLabels(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"action", "page"}, labels)
}

func TestSessionService_GetDistinctAlertTypes(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Seed sessions with different alert types.
	seedDashboardSession(t, client.Client, "data1", "type-a", "k8s-analysis", 10, 5, 15, 0)
	seedDashboardSession(t, client.Client, "data2", "type-b", "k8s-analysis", 10, 5, 15, 0)
	seedDashboardSession(t, client.Client, "data3", "type-a", "k8s-analysis", 10, 5, 15, 0) // duplicate

	types, err := service.GetDistinctAlertTypes(ctx)
	require.NoError(t, err)
	assert.Len(t, types, 2)
	assert.Contains(t, types, "type-a")
	assert.Contains(t, types, "type-b")
}

func TestSessionService_GetSessionStatus(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("returns status for in-progress session with nil optional fields", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "alert under investigation",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = service.UpdateSessionStatus(ctx, session.ID, alertsession.StatusInProgress)
		require.NoError(t, err)

		status, err := service.GetSessionStatus(ctx, session.ID)
		require.NoError(t, err)

		assert.Equal(t, session.ID, status.ID)
		assert.Equal(t, "in_progress", status.Status)
		assert.Nil(t, status.FinalAnalysis)
		assert.Nil(t, status.ExecutiveSummary)
		assert.Nil(t, status.ErrorMessage)
		assert.Nil(t, status.Labels)
		assert.Nil(t, status.ReviewStatus)
		assert.Nil(t, status.Assignee)
		assert.Nil(t, status.QualityRating)
		assert.Nil(t, status.ActionTaken)
		assert.Nil(t, status.InvestigationFeedback)

		raw, err := json.Marshal(status)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"labels":null`)
		assertStatusReviewJSON(t, status, nil, nil, nil, nil, nil)
	})

	t.Run("returns status for completed session", func(t *testing.T) {
		sessionID := seedDashboardSession(t, client.Client,
			"status poll data", "pod-crash", "k8s-analysis",
			100, 50, 150, 1)

		status, err := service.GetSessionStatus(ctx, sessionID)
		require.NoError(t, err)

		assert.Equal(t, sessionID, status.ID)
		assert.Equal(t, "completed", status.Status)
		require.NotNil(t, status.FinalAnalysis)
		assert.Contains(t, *status.FinalAnalysis, "status poll data")
		require.NotNil(t, status.ExecutiveSummary)
		assert.Contains(t, *status.ExecutiveSummary, "status poll data")
		assert.Nil(t, status.ErrorMessage)
		assert.Nil(t, status.Labels)
		assert.Nil(t, status.ReviewStatus)
		assert.Nil(t, status.Assignee)
		assert.Nil(t, status.QualityRating)
		assert.Nil(t, status.ActionTaken)
		assert.Nil(t, status.InvestigationFeedback)

		raw, err := json.Marshal(status)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"labels":null`)
		assertStatusReviewJSON(t, status, nil, nil, nil, nil, nil)
	})

	t.Run("labels empty array vs populated", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "labels json",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCompleted).
			SetLabels([]string{}).
			Exec(ctx)
		require.NoError(t, err)

		status, err := service.GetSessionStatus(ctx, session.ID)
		require.NoError(t, err)
		require.NotNil(t, status.Labels)
		assert.Empty(t, status.Labels)

		raw, err := json.Marshal(status)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"labels":[]`)

		detailEmpty, err := service.GetSessionDetail(ctx, session.ID)
		require.NoError(t, err)
		require.NotNil(t, detailEmpty.Labels)
		assert.Empty(t, detailEmpty.Labels)
		emptyDetailRaw, err := json.Marshal(detailEmpty)
		require.NoError(t, err)
		assert.Contains(t, string(emptyDetailRaw), `"labels":[]`)

		err = client.AlertSession.UpdateOneID(session.ID).
			SetLabels([]string{"page"}).
			Exec(ctx)
		require.NoError(t, err)

		status, err = service.GetSessionStatus(ctx, session.ID)
		require.NoError(t, err)
		assert.Equal(t, []string{"page"}, status.Labels)

		raw, err = json.Marshal(status)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"labels":["page"]`)

		detail, err := service.GetSessionDetail(ctx, session.ID)
		require.NoError(t, err)
		assert.Equal(t, []string{"page"}, detail.Labels)
		detailRaw, err := json.Marshal(detail)
		require.NoError(t, err)
		assert.Contains(t, string(detailRaw), `"labels":["page"]`)
	})

	t.Run("fields null vs empty object vs populated", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "fields json",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		assertFieldsJSON := func(t *testing.T, want string) {
			t.Helper()
			status, err := service.GetSessionStatus(ctx, session.ID)
			require.NoError(t, err)
			raw, err := json.Marshal(status)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"fields":`+want)

			detail, err := service.GetSessionDetail(ctx, session.ID)
			require.NoError(t, err)
			raw, err = json.Marshal(detail)
			require.NoError(t, err)
			assert.Contains(t, string(raw), `"fields":`+want)
		}

		assertFieldsJSON(t, "null")

		require.NoError(t, client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCompleted).
			SetFields(map[string][]string{}).
			Exec(ctx))
		assertFieldsJSON(t, "{}")

		require.NoError(t, client.AlertSession.UpdateOneID(session.ID).
			SetFields(map[string][]string{"hosts": {"node-17"}}).
			Exec(ctx))
		assertFieldsJSON(t, `{"hosts":["node-17"]}`)
	})

	t.Run("copies review columns onto status", func(t *testing.T) {
		tests := []struct {
			name                      string
			setup                     func(*ent.AlertSessionUpdateOne) *ent.AlertSessionUpdateOne
			wantReviewStatus          any
			wantAssignee              any
			wantQualityRating         any
			wantActionTaken           any
			wantInvestigationFeedback any
		}{
			{
				name: "needs_review only",
				setup: func(u *ent.AlertSessionUpdateOne) *ent.AlertSessionUpdateOne {
					return u.SetReviewStatus(alertsession.ReviewStatusNeedsReview)
				},
				wantReviewStatus: string(alertsession.ReviewStatusNeedsReview),
			},
			{
				name: "in_progress with assignee",
				setup: func(u *ent.AlertSessionUpdateOne) *ent.AlertSessionUpdateOne {
					return u.SetReviewStatus(alertsession.ReviewStatusInProgress).SetAssignee("alice")
				},
				wantReviewStatus: string(alertsession.ReviewStatusInProgress),
				wantAssignee:     "alice",
			},
			{
				name: "reviewed with all fields",
				setup: func(u *ent.AlertSessionUpdateOne) *ent.AlertSessionUpdateOne {
					return u.SetReviewStatus(alertsession.ReviewStatusReviewed).
						SetAssignee("alice").
						SetQualityRating(alertsession.QualityRatingAccurate).
						SetActionTaken("banned user").
						SetInvestigationFeedback("helpful")
				},
				wantReviewStatus:          string(alertsession.ReviewStatusReviewed),
				wantAssignee:              "alice",
				wantQualityRating:         string(alertsession.QualityRatingAccurate),
				wantActionTaken:           "banned user",
				wantInvestigationFeedback: "helpful",
			},
			{
				name: "reviewed without quality_rating",
				setup: func(u *ent.AlertSessionUpdateOne) *ent.AlertSessionUpdateOne {
					return u.SetReviewStatus(alertsession.ReviewStatusReviewed).SetAssignee("alice")
				},
				wantReviewStatus: string(alertsession.ReviewStatusReviewed),
				wantAssignee:     "alice",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := models.CreateSessionRequest{
					SessionID: uuid.New().String(),
					AlertData: "review status poll",
					AgentType: "kubernetes",
					ChainID:   "k8s-analysis",
				}
				session, err := service.CreateSession(ctx, req)
				require.NoError(t, err)

				err = tt.setup(client.AlertSession.UpdateOneID(session.ID).
					SetStatus(alertsession.StatusCompleted)).Exec(ctx)
				require.NoError(t, err)

				status, err := service.GetSessionStatus(ctx, session.ID)
				require.NoError(t, err)
				assertStatusReviewJSON(t, status,
					tt.wantReviewStatus, tt.wantAssignee, tt.wantQualityRating,
					tt.wantActionTaken, tt.wantInvestigationFeedback)
			})
		}
	})

	t.Run("returns ErrNotFound for nonexistent session", func(t *testing.T) {
		_, err := service.GetSessionStatus(ctx, "nonexistent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("excludes soft-deleted session", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "soft-deleted session",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		err = client.AlertSession.UpdateOneID(session.ID).
			SetDeletedAt(time.Now()).
			Exec(ctx)
		require.NoError(t, err)

		_, err = service.GetSessionStatus(ctx, session.ID)
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("copies cancel metadata onto status and detail", func(t *testing.T) {
		req := models.CreateSessionRequest{
			SessionID: uuid.New().String(),
			AlertData: "cancelled session",
			AgentType: "kubernetes",
			ChainID:   "k8s-analysis",
		}
		session, err := service.CreateSession(ctx, req)
		require.NoError(t, err)

		reason := "duplicate alert"
		err = client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCancelled).
			SetCancelledBy("alice@example.com").
			SetCancelReason(reason).
			Exec(ctx)
		require.NoError(t, err)

		status, err := service.GetSessionStatus(ctx, session.ID)
		require.NoError(t, err)
		require.NotNil(t, status.CancelledBy)
		assert.Equal(t, "alice@example.com", *status.CancelledBy)
		require.NotNil(t, status.CancelReason)
		assert.Equal(t, reason, *status.CancelReason)

		detail, err := service.GetSessionDetail(ctx, session.ID)
		require.NoError(t, err)
		require.NotNil(t, detail.CancelledBy)
		assert.Equal(t, "alice@example.com", *detail.CancelledBy)
		require.NotNil(t, detail.CancelReason)
		assert.Equal(t, reason, *detail.CancelReason)

		list, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 50, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		var item *models.DashboardSessionItem
		for i := range list.Sessions {
			if list.Sessions[i].ID == session.ID {
				item = &list.Sessions[i]
				break
			}
		}
		require.NotNil(t, item)
		require.NotNil(t, item.CancelledBy)
		assert.Equal(t, "alice@example.com", *item.CancelledBy)
		require.NotNil(t, item.CancelReason)
		assert.Equal(t, reason, *item.CancelReason)
	})
}

func TestSessionService_GetDistinctChainIDs(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	seedDashboardSession(t, client.Client, "data1", "test", "k8s-analysis", 10, 5, 15, 0)
	seedDashboardSession(t, client.Client, "data2", "test", "test-chain", 10, 5, 15, 0)

	chains, err := service.GetDistinctChainIDs(ctx)
	require.NoError(t, err)
	assert.Len(t, chains, 2)
	assert.Contains(t, chains, "k8s-analysis")
	assert.Contains(t, chains, "test-chain")
}
