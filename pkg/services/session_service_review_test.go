package services

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent"
	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/ent/alertsession"
	"github.com/codeready-toolchain/tarsy/ent/sessionreviewactivity"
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

// seedActiveSession creates a session in the given non-terminal status with NULL
// review_status (simulates an actively investigating session for the triage view).
func seedActiveSession(t *testing.T, service *SessionService, status alertsession.Status) string {
	t.Helper()
	ctx := context.Background()

	req := models.CreateSessionRequest{
		SessionID: uuid.New().String(),
		AlertData: "test alert",
		AgentType: "kubernetes",
		ChainID:   "k8s-analysis",
	}
	sess, err := service.CreateSession(ctx, req)
	require.NoError(t, err)

	if status != alertsession.StatusPending {
		require.NoError(t, service.UpdateSessionStatus(ctx, sess.ID, status))
	}
	return sess.ID
}

// seedReviewSession creates a completed session with the given review_status.
// If reviewStatus is empty, review_status stays NULL (simulates active session).
func seedReviewSession(t *testing.T, service *SessionService, reviewStatus string, assignee string) string {
	t.Helper()
	ctx := context.Background()

	req := models.CreateSessionRequest{
		SessionID: uuid.New().String(),
		AlertData: "test alert",
		AgentType: "kubernetes",
		ChainID:   "k8s-analysis",
	}
	sess, err := service.CreateSession(ctx, req)
	require.NoError(t, err)

	// Move to completed terminal state.
	require.NoError(t, service.UpdateSessionStatus(ctx, sess.ID, alertsession.StatusCompleted))

	if reviewStatus == "" {
		return sess.ID
	}

	// Set review_status directly via the client.
	update := service.client.AlertSession.UpdateOneID(sess.ID).
		SetReviewStatus(alertsession.ReviewStatus(reviewStatus))
	if assignee != "" {
		update = update.SetAssignee(assignee).SetAssignedAt(time.Now())
	}
	if reviewStatus == "reviewed" {
		update = update.SetReviewedAt(time.Now()).
			SetQualityRating(alertsession.QualityRatingAccurate)
	}
	require.NoError(t, update.Exec(ctx))
	return sess.ID
}

// doReview is a test helper that calls UpdateReviewStatus for a single session
// and returns the updated ent session (or fails the test on error).
func doReview(t *testing.T, service *SessionService, id string, req models.UpdateReviewRequest) *ent.AlertSession {
	t.Helper()
	req.SessionIDs = []string{id}
	resp, updated := service.UpdateReviewStatus(context.Background(), req)
	require.Len(t, resp.Results, 1)
	require.True(t, resp.Results[0].Success, "expected success, got error: %s", resp.Results[0].Error)
	require.Len(t, updated, 1)
	return updated[0].Session
}

// doReviewResult is like doReview but returns the full reviewResult (including PreviousRating).
func doReviewResult(t *testing.T, service *SessionService, id string, req models.UpdateReviewRequest) ReviewResult {
	t.Helper()
	req.SessionIDs = []string{id}
	resp, updated := service.UpdateReviewStatus(context.Background(), req)
	require.Len(t, resp.Results, 1)
	require.True(t, resp.Results[0].Success, "expected success, got error: %s", resp.Results[0].Error)
	require.Len(t, updated, 1)
	return updated[0]
}

// doReviewExpectError is a test helper that calls UpdateReviewStatus for a single
// session and asserts that the per-session result reports a failure.
func doReviewExpectError(t *testing.T, service *SessionService, id string, req models.UpdateReviewRequest) string {
	t.Helper()
	req.SessionIDs = []string{id}
	resp, updated := service.UpdateReviewStatus(context.Background(), req)
	require.Len(t, resp.Results, 1)
	require.False(t, resp.Results[0].Success, "expected failure, but got success")
	assert.Empty(t, updated)
	return resp.Results[0].Error
}

func TestSessionService_UpdateReviewStatus(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)

	t.Run("claim from needs_review", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "claim",
			Actor:  "john@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusInProgress, *sess.ReviewStatus)
		assert.NotNil(t, sess.Assignee)
		assert.Equal(t, "john@test.com", *sess.Assignee)
		assert.NotNil(t, sess.AssignedAt)
	})

	t.Run("claim reassignment from in_progress", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "claim",
			Actor:  "bob@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusInProgress, *sess.ReviewStatus)
		assert.Equal(t, "bob@test.com", *sess.Assignee)
	})

	t.Run("claim conflict from reviewed", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "claim",
			Actor:  "bob@test.com",
		})
		assert.Contains(t, errMsg, "conflict")
	})

	t.Run("unclaim from in_progress", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "unclaim",
			Actor:  "john@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusNeedsReview, *sess.ReviewStatus)
		assert.Nil(t, sess.Assignee)
		assert.Nil(t, sess.AssignedAt)
	})

	t.Run("unclaim conflict from needs_review", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "unclaim",
			Actor:  "john@test.com",
		})
		assert.Contains(t, errMsg, "conflict")
	})

	t.Run("complete from in_progress", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")
		rating := "accurate"
		actionTaken := "Applied fix from runbook"
		feedback := "Thorough investigation"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:                "complete",
			Actor:                 "john@test.com",
			QualityRating:         &rating,
			ActionTaken:           &actionTaken,
			InvestigationFeedback: &feedback,
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.NotNil(t, sess.ReviewedAt)
		assert.NotNil(t, sess.QualityRating)
		assert.Equal(t, alertsession.QualityRatingAccurate, *sess.QualityRating)
		assert.NotNil(t, sess.ActionTaken)
		assert.Equal(t, "Applied fix from runbook", *sess.ActionTaken)
		assert.NotNil(t, sess.InvestigationFeedback)
		assert.Equal(t, "Thorough investigation", *sess.InvestigationFeedback)

		// Verify activity record stores quality fields.
		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1)
		act := activities[0]
		assert.Equal(t, sessionreviewactivity.ActionComplete, act.Action)
		require.NotNil(t, act.QualityRating)
		assert.Equal(t, sessionreviewactivity.QualityRatingAccurate, *act.QualityRating)
		require.NotNil(t, act.Note)
		assert.Equal(t, "Applied fix from runbook", *act.Note)
		require.NotNil(t, act.InvestigationFeedback)
		assert.Equal(t, "Thorough investigation", *act.InvestigationFeedback)
	})

	t.Run("direct complete from needs_review", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		rating := "inaccurate"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "john@test.com",
			QualityRating: &rating,
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.Equal(t, "john@test.com", *sess.Assignee, "direct complete should auto-assign")
		assert.Equal(t, alertsession.QualityRatingInaccurate, *sess.QualityRating)

		// Direct complete should create 2 activity rows (claim + complete).
		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 2)
		assert.Equal(t, "claim", string(activities[0].Action))
		assert.Equal(t, "complete", string(activities[1].Action))
	})

	t.Run("complete with only quality_rating omits optional fields", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")
		rating := "partially_accurate"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "john@test.com",
			QualityRating: &rating,
		})
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.Equal(t, alertsession.QualityRatingPartiallyAccurate, *sess.QualityRating)
		assert.Nil(t, sess.ActionTaken)
		assert.Nil(t, sess.InvestigationFeedback)
	})

	t.Run("complete without quality_rating returns error", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "complete",
			Actor:  "john@test.com",
		})
		assert.Contains(t, errMsg, "quality_rating")
	})

	t.Run("complete with invalid quality_rating returns error", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")
		badRating := "excellent"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "john@test.com",
			QualityRating: &badRating,
		})
		assert.Contains(t, errMsg, "quality_rating")
		assert.Contains(t, errMsg, "invalid")
	})

	t.Run("complete from reviewed upgrades rating", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")
		rating := "inaccurate"
		actionTaken := "Changed my mind"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "bob@test.com",
			QualityRating: &rating,
			ActionTaken:   &actionTaken,
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		require.NotNil(t, sess.QualityRating)
		assert.Equal(t, alertsession.QualityRatingInaccurate, *sess.QualityRating)
		require.NotNil(t, sess.ActionTaken)
		assert.Equal(t, "Changed my mind", *sess.ActionTaken)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1)
		assert.Equal(t, sessionreviewactivity.ActionComplete, activities[0].Action)
		require.NotNil(t, activities[0].FromStatus)
		assert.Equal(t, sessionreviewactivity.FromStatusReviewed, *activities[0].FromStatus)
	})

	t.Run("complete from NULL review_status", func(t *testing.T) {
		id := seedReviewSession(t, service, "", "")
		rating := "accurate"
		actionTaken := "Escalated"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "alice@test.com",
			QualityRating: &rating,
			ActionTaken:   &actionTaken,
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.Equal(t, "alice@test.com", *sess.Assignee)
		assert.Equal(t, alertsession.QualityRatingAccurate, *sess.QualityRating)
		assert.Equal(t, "Escalated", *sess.ActionTaken)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1, "complete from NULL should produce a single activity")
		assert.Equal(t, sessionreviewactivity.ActionComplete, activities[0].Action)
		assert.Nil(t, activities[0].FromStatus, "from_status should be nil for NULL transition")
	})

	t.Run("claim from NULL review_status", func(t *testing.T) {
		id := seedReviewSession(t, service, "", "")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "claim",
			Actor:  "alice@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusInProgress, *sess.ReviewStatus)
		assert.Equal(t, "alice@test.com", *sess.Assignee)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1)
		assert.Equal(t, sessionreviewactivity.ActionClaim, activities[0].Action)
		assert.Nil(t, activities[0].FromStatus, "from_status should be nil for NULL transition")
	})

	t.Run("reopen from reviewed", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "reopen",
			Actor:  "bob@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusNeedsReview, *sess.ReviewStatus)
		assert.Nil(t, sess.Assignee)
		assert.Nil(t, sess.AssignedAt)
		assert.Nil(t, sess.ReviewedAt)
		assert.Nil(t, sess.QualityRating)
		assert.Nil(t, sess.ActionTaken)
		assert.Nil(t, sess.InvestigationFeedback)
	})

	t.Run("reopen conflict from needs_review", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "reopen",
			Actor:  "john@test.com",
		})
		assert.Contains(t, errMsg, "conflict")
	})

	t.Run("acknowledge from needs_review", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "acknowledge",
			Actor:  "alice@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		require.NotNil(t, sess.Assignee)
		assert.Equal(t, "alice@test.com", *sess.Assignee)
		assert.NotNil(t, sess.AssignedAt)
		assert.NotNil(t, sess.ReviewedAt)
		assert.Nil(t, sess.QualityRating)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 2)
		assert.Equal(t, sessionreviewactivity.ActionClaim, activities[0].Action)
		assert.Equal(t, sessionreviewactivity.ActionAcknowledge, activities[1].Action)
		assert.Nil(t, activities[1].QualityRating)
	})

	t.Run("acknowledge from in_progress", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "alice@test.com")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "acknowledge",
			Actor:  "alice@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.NotNil(t, sess.ReviewedAt)
		assert.Nil(t, sess.QualityRating)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1)
		assert.Equal(t, sessionreviewactivity.ActionAcknowledge, activities[0].Action)
	})

	t.Run("acknowledge from reviewed clears rating", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "alice@test.com")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "acknowledge",
			Actor:  "alice@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.Nil(t, sess.QualityRating, "acknowledge should clear quality_rating")
		assert.Nil(t, sess.ActionTaken, "acknowledge should clear action_taken")
		assert.Nil(t, sess.InvestigationFeedback, "acknowledge should clear investigation_feedback")

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1)
		assert.Equal(t, sessionreviewactivity.ActionAcknowledge, activities[0].Action)
		require.NotNil(t, activities[0].FromStatus)
		assert.Equal(t, sessionreviewactivity.FromStatusReviewed, *activities[0].FromStatus)
	})

	t.Run("acknowledge from NULL review_status", func(t *testing.T) {
		id := seedReviewSession(t, service, "", "")

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action: "acknowledge",
			Actor:  "alice@test.com",
		})
		require.NotNil(t, sess.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus)
		assert.Equal(t, "alice@test.com", *sess.Assignee)
		assert.NotNil(t, sess.ReviewedAt)
		assert.Nil(t, sess.QualityRating)

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 1, "acknowledge from NULL should produce a single activity")
		assert.Equal(t, sessionreviewactivity.ActionAcknowledge, activities[0].Action)
		assert.Nil(t, activities[0].FromStatus, "from_status should be nil for NULL transition")
	})

	t.Run("acknowledge rejects quality_rating", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		rating := "accurate"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:        "acknowledge",
			Actor:         "alice@test.com",
			QualityRating: &rating,
		})
		assert.Contains(t, errMsg, "quality_rating")
	})

	t.Run("acknowledge rejects action_taken", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		actionTaken := "Some action"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:      "acknowledge",
			Actor:       "alice@test.com",
			ActionTaken: &actionTaken,
		})
		assert.Contains(t, errMsg, "action_taken")
	})

	t.Run("acknowledge rejects investigation_feedback", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		feedback := "Some feedback"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:                "acknowledge",
			Actor:                 "alice@test.com",
			InvestigationFeedback: &feedback,
		})
		assert.Contains(t, errMsg, "investigation_feedback")
	})

	t.Run("update_feedback on reviewed session", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")
		rating := "partially_accurate"
		actionTaken := "Updated fix details"
		feedback := "Missed some context"

		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:                "update_feedback",
			Actor:                 "john@test.com",
			QualityRating:         &rating,
			ActionTaken:           &actionTaken,
			InvestigationFeedback: &feedback,
		})
		require.NotNil(t, sess.QualityRating)
		assert.Equal(t, alertsession.QualityRatingPartiallyAccurate, *sess.QualityRating)
		require.NotNil(t, sess.ActionTaken)
		assert.Equal(t, "Updated fix details", *sess.ActionTaken)
		require.NotNil(t, sess.InvestigationFeedback)
		assert.Equal(t, "Missed some context", *sess.InvestigationFeedback)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *sess.ReviewStatus, "status should not change")

		ctx := context.Background()
		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		last := activities[len(activities)-1]
		assert.Equal(t, sessionreviewactivity.ActionUpdateFeedback, last.Action)
		assert.Equal(t, "john@test.com", last.Actor)
		require.NotNil(t, last.QualityRating)
		assert.Equal(t, sessionreviewactivity.QualityRatingPartiallyAccurate, *last.QualityRating)
		require.NotNil(t, last.Note)
		assert.Equal(t, "Updated fix details", *last.Note)
		require.NotNil(t, last.InvestigationFeedback)
		assert.Equal(t, "Missed some context", *last.InvestigationFeedback)
	})

	t.Run("update_feedback partial update snapshots full state", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")

		// Seed action_taken and investigation_feedback so the partial update has
		// existing values to snapshot.
		ctx := context.Background()
		require.NoError(t, service.client.AlertSession.UpdateOneID(id).
			SetActionTaken("Original action").
			SetInvestigationFeedback("Original feedback").
			Exec(ctx))

		newRating := "inaccurate"
		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "update_feedback",
			Actor:         "john@test.com",
			QualityRating: &newRating,
		})
		require.NotNil(t, sess.QualityRating)
		assert.Equal(t, alertsession.QualityRatingInaccurate, *sess.QualityRating)

		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		last := activities[len(activities)-1]
		assert.Equal(t, sessionreviewactivity.ActionUpdateFeedback, last.Action)
		require.NotNil(t, last.QualityRating)
		assert.Equal(t, sessionreviewactivity.QualityRatingInaccurate, *last.QualityRating)
		require.NotNil(t, last.Note, "activity should snapshot existing action_taken")
		assert.Equal(t, "Original action", *last.Note)
		require.NotNil(t, last.InvestigationFeedback, "activity should snapshot existing investigation_feedback")
		assert.Equal(t, "Original feedback", *last.InvestigationFeedback)
	})

	t.Run("update_feedback clears action_taken and investigation_feedback with empty string", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")

		ctx := context.Background()
		require.NoError(t, service.client.AlertSession.UpdateOneID(id).
			SetActionTaken("Original action").
			SetInvestigationFeedback("Original feedback").
			Exec(ctx))

		emptyStr := ""
		rating := "accurate"
		sess := doReview(t, service, id, models.UpdateReviewRequest{
			Action:                "update_feedback",
			Actor:                 "john@test.com",
			QualityRating:         &rating,
			ActionTaken:           &emptyStr,
			InvestigationFeedback: &emptyStr,
		})
		assert.Nil(t, sess.ActionTaken, "empty string should clear action_taken to nil")
		assert.Nil(t, sess.InvestigationFeedback, "empty string should clear investigation_feedback to nil")

		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		last := activities[len(activities)-1]
		assert.Equal(t, sessionreviewactivity.ActionUpdateFeedback, last.Action)
		assert.Nil(t, last.Note, "activity snapshot should be nil for cleared action_taken")
		assert.Nil(t, last.InvestigationFeedback, "activity snapshot should be nil for cleared investigation_feedback")
	})

	t.Run("update_feedback with invalid quality_rating returns error", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")
		badRating := "perfect"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:        "update_feedback",
			Actor:         "john@test.com",
			QualityRating: &badRating,
		})
		assert.Contains(t, errMsg, "quality_rating")
		assert.Contains(t, errMsg, "invalid")
	})

	t.Run("update_feedback requires at least one field", func(t *testing.T) {
		id := seedReviewSession(t, service, "reviewed", "john@test.com")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "update_feedback",
			Actor:  "john@test.com",
		})
		assert.Contains(t, errMsg, "at least one field")
	})

	t.Run("update_feedback conflict on non-reviewed session", func(t *testing.T) {
		id := seedReviewSession(t, service, "in_progress", "john@test.com")
		rating := "accurate"

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action:        "update_feedback",
			Actor:         "john@test.com",
			QualityRating: &rating,
		})
		assert.Contains(t, errMsg, "conflict")
	})

	t.Run("unknown action returns error", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		errMsg := doReviewExpectError(t, service, id, models.UpdateReviewRequest{
			Action: "bogus",
			Actor:  "john@test.com",
		})
		assert.Contains(t, errMsg, "unknown action")
	})

	t.Run("multiple sessions in one call", func(t *testing.T) {
		id1 := seedReviewSession(t, service, "needs_review", "")
		id2 := seedReviewSession(t, service, "needs_review", "")

		resp, updated := service.UpdateReviewStatus(context.Background(), models.UpdateReviewRequest{
			SessionIDs: []string{id1, id2},
			Action:     "claim",
			Actor:      "john@test.com",
		})
		require.Len(t, resp.Results, 2)
		assert.True(t, resp.Results[0].Success)
		assert.True(t, resp.Results[1].Success)
		assert.Len(t, updated, 2)
	})

	t.Run("partial failure when some sessions conflict", func(t *testing.T) {
		goodID := seedReviewSession(t, service, "needs_review", "")
		conflictID := seedReviewSession(t, service, "reviewed", "john@test.com")

		resp, updated := service.UpdateReviewStatus(context.Background(), models.UpdateReviewRequest{
			SessionIDs: []string{goodID, conflictID},
			Action:     "claim",
			Actor:      "bob@test.com",
		})
		require.Len(t, resp.Results, 2)
		assert.True(t, resp.Results[0].Success)
		assert.False(t, resp.Results[1].Success)
		assert.NotEmpty(t, resp.Results[1].Error)
		assert.Len(t, updated, 1)
		assert.Equal(t, goodID, updated[0].Session.ID)
	})

	t.Run("empty session IDs returns empty results", func(t *testing.T) {
		resp, updated := service.UpdateReviewStatus(context.Background(), models.UpdateReviewRequest{
			SessionIDs: []string{},
			Action:     "claim",
			Actor:      "john@test.com",
		})
		assert.Empty(t, resp.Results)
		assert.Empty(t, updated)
	})
}

func TestUpdateReviewStatus_PreviousRating(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)

	t.Run("complete sets nil PreviousRating", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		rating := "accurate"
		result := doReviewResult(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "alice@test.com",
			QualityRating: &rating,
		})
		assert.Nil(t, result.PreviousRating)
		assert.NotNil(t, result.Session.QualityRating)
	})

	t.Run("update_feedback with rating change populates PreviousRating", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		rating := "accurate"
		doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "alice@test.com",
			QualityRating: &rating,
		})

		newRating := "inaccurate"
		result := doReviewResult(t, service, id, models.UpdateReviewRequest{
			Action:        "update_feedback",
			Actor:         "alice@test.com",
			QualityRating: &newRating,
		})
		require.NotNil(t, result.PreviousRating)
		assert.Equal(t, alertsession.QualityRatingAccurate, *result.PreviousRating)
		require.NotNil(t, result.Session.QualityRating)
		assert.Equal(t, alertsession.QualityRatingInaccurate, *result.Session.QualityRating)
	})

	t.Run("update_feedback text only keeps PreviousRating matching current", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		rating := "partially_accurate"
		doReview(t, service, id, models.UpdateReviewRequest{
			Action:        "complete",
			Actor:         "alice@test.com",
			QualityRating: &rating,
		})

		note := "updated note"
		result := doReviewResult(t, service, id, models.UpdateReviewRequest{
			Action:      "update_feedback",
			Actor:       "alice@test.com",
			ActionTaken: &note,
		})
		require.NotNil(t, result.PreviousRating)
		assert.Equal(t, alertsession.QualityRatingPartiallyAccurate, *result.PreviousRating)
		require.NotNil(t, result.Session.QualityRating)
		assert.Equal(t, alertsession.QualityRatingPartiallyAccurate, *result.Session.QualityRating)
	})

	t.Run("acknowledge sets nil PreviousRating", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		result := doReviewResult(t, service, id, models.UpdateReviewRequest{
			Action: "acknowledge",
			Actor:  "alice@test.com",
		})
		assert.Nil(t, result.PreviousRating)
		assert.Nil(t, result.Session.QualityRating)
	})

	t.Run("claim sets nil PreviousRating", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")
		result := doReviewResult(t, service, id, models.UpdateReviewRequest{
			Action: "claim",
			Actor:  "alice@test.com",
		})
		assert.Nil(t, result.PreviousRating)
	})
}

func TestSessionService_GetReviewActivity(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	t.Run("returns activities in chronological order", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		// Perform claim then complete — creates 2 activity rows.
		doReview(t, service, id, models.UpdateReviewRequest{
			Action: "claim", Actor: "john@test.com",
		})

		rating := "accurate"
		doReview(t, service, id, models.UpdateReviewRequest{
			Action: "complete", Actor: "john@test.com", QualityRating: &rating,
		})

		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		require.Len(t, activities, 2)
		assert.Equal(t, "claim", string(activities[0].Action))
		assert.Equal(t, "complete", string(activities[1].Action))
		assert.True(t, !activities[0].CreatedAt.After(activities[1].CreatedAt))
	})

	t.Run("empty for session with no activity", func(t *testing.T) {
		id := seedReviewSession(t, service, "needs_review", "")

		activities, err := service.GetReviewActivity(ctx, id)
		require.NoError(t, err)
		assert.Empty(t, activities)
	})

	t.Run("not found for missing session", func(t *testing.T) {
		_, err := service.GetReviewActivity(ctx, "nonexistent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestSessionService_GetTriageGroup(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Seed sessions across all 4 triage groups.
	investigatingID := seedActiveSession(t, service, alertsession.StatusInProgress)
	pendingID := seedActiveSession(t, service, alertsession.StatusPending)
	needsReviewID := seedReviewSession(t, service, "needs_review", "")
	inProgressID := seedReviewSession(t, service, "in_progress", "john@test.com")
	reviewedID1 := seedReviewSession(t, service, "reviewed", "john@test.com")
	reviewedID2 := seedReviewSession(t, service, "reviewed", "bob@test.com")
	reviewedID3 := seedReviewSession(t, service, "reviewed", "john@test.com")

	defaultParams := models.TriageGroupParams{Page: 1, PageSize: 20}

	t.Run("investigating group", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupInvestigating, defaultParams)
		require.NoError(t, err)

		assert.Equal(t, 2, result.Count)
		assert.Equal(t, 1, result.Page)
		assert.Equal(t, 1, result.TotalPages)
		ids := collectIDs(result.Sessions)
		assert.Contains(t, ids, investigatingID)
		assert.Contains(t, ids, pendingID)

		for _, s := range result.Sessions {
			assert.Nil(t, s.ReviewStatus)
		}
	})

	t.Run("needs_review group", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupNeedsReview, defaultParams)
		require.NoError(t, err)

		assert.Equal(t, 1, result.Count)
		assert.Equal(t, needsReviewID, result.Sessions[0].ID)
	})

	t.Run("in_progress group", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupInProgress, defaultParams)
		require.NoError(t, err)

		assert.Equal(t, 1, result.Count)
		assert.Equal(t, inProgressID, result.Sessions[0].ID)
		require.NotNil(t, result.Sessions[0].Assignee)
		assert.Equal(t, "john@test.com", *result.Sessions[0].Assignee)
		require.NotNil(t, result.Sessions[0].ReviewStatus)
		assert.Equal(t, "in_progress", *result.Sessions[0].ReviewStatus)
	})

	t.Run("reviewed group", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, defaultParams)
		require.NoError(t, err)

		assert.Equal(t, 3, result.Count)
		assert.Len(t, result.Sessions, 3)
		for _, s := range result.Sessions {
			require.NotNil(t, s.ReviewStatus)
			assert.Equal(t, "reviewed", *s.ReviewStatus)
		}
	})

	t.Run("pagination", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 2,
		})
		require.NoError(t, err)

		assert.Equal(t, 3, result.Count)
		assert.Equal(t, 1, result.Page)
		assert.Equal(t, 2, result.PageSize)
		assert.Equal(t, 2, result.TotalPages)
		assert.Len(t, result.Sessions, 2)

		// Page 2 should return the remaining session.
		result2, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 2, PageSize: 2,
		})
		require.NoError(t, err)
		assert.Equal(t, 3, result2.Count)
		assert.Equal(t, 2, result2.Page)
		assert.Len(t, result2.Sessions, 1)
	})

	t.Run("assignee filter", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 20, Assignee: strPtr("john@test.com"),
		})
		require.NoError(t, err)

		assert.Equal(t, 2, result.Count)
		ids := collectIDs(result.Sessions)
		assert.Contains(t, ids, reviewedID1)
		assert.Contains(t, ids, reviewedID3)
		assert.NotContains(t, ids, reviewedID2)
	})

	t.Run("unassigned filter", func(t *testing.T) {
		unassignedID := seedReviewSession(t, service, "reviewed", "")
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 20, Assignee: strPtr(""),
		})
		require.NoError(t, err)

		assert.Equal(t, 1, result.Count)
		ids := collectIDs(result.Sessions)
		assert.Contains(t, ids, unassignedID)
		assert.NotContains(t, ids, reviewedID1)
		assert.NotContains(t, ids, reviewedID2)
	})

	t.Run("empty group", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 20, Assignee: strPtr("nobody@test.com"),
		})
		require.NoError(t, err)

		assert.Equal(t, 0, result.Count)
		assert.Equal(t, 1, result.TotalPages)
		assert.Empty(t, result.Sessions)
	})

	t.Run("includes quality fields in reviewed group", func(t *testing.T) {
		actionText := "Root cause was memory leak"
		feedbackText := "Good coverage of the issue"
		service.client.AlertSession.UpdateOneID(reviewedID1).
			SetActionTaken(actionText).
			SetInvestigationFeedback(feedbackText).
			ExecX(ctx)

		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 20, Assignee: strPtr("john@test.com"),
		})
		require.NoError(t, err)

		var found bool
		for _, s := range result.Sessions {
			if s.ID == reviewedID1 {
				found = true
				require.NotNil(t, s.QualityRating)
				assert.Equal(t, "accurate", *s.QualityRating)
				require.NotNil(t, s.ActionTaken)
				assert.Equal(t, actionText, *s.ActionTaken)
				require.NotNil(t, s.InvestigationFeedback)
				assert.Equal(t, feedbackText, *s.InvestigationFeedback)
			}
		}
		assert.True(t, found, "reviewedID1 should be in results")
	})

	t.Run("page beyond total is clamped", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 999, PageSize: 20,
		})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, result.Page, 1)
		expectedTotalPages := (result.Count + result.PageSize - 1) / result.PageSize
		if expectedTotalPages == 0 {
			expectedTotalPages = 1
		}
		assert.LessOrEqual(t, result.Page, expectedTotalPages)
		assert.LessOrEqual(t, len(result.Sessions), result.PageSize)
		assert.LessOrEqual(t, len(result.Sessions), result.Count)
	})

	t.Run("zero pageSize defaults to 20", func(t *testing.T) {
		result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed, models.TriageGroupParams{
			Page: 1, PageSize: 0,
		})
		require.NoError(t, err)
		assert.Equal(t, 20, result.PageSize)
		expected := result.Count
		if expected > result.PageSize {
			expected = result.PageSize
		}
		assert.Equal(t, expected, len(result.Sessions))
	})

	t.Run("unknown group returns validation error", func(t *testing.T) {
		_, err := service.GetTriageGroup(ctx, "bogus", defaultParams)
		assert.True(t, IsValidationError(err))
	})

	t.Run("includes scoring fields", func(t *testing.T) {
		client.SessionScore.Create().
			SetID(uuid.New().String()).
			SetSessionID(needsReviewID).
			SetTotalScore(88).
			SetScoreTriggeredBy("auto").
			SetStatus(sessionscore.StatusCompleted).
			SaveX(ctx)

		result, err := service.GetTriageGroup(ctx, models.TriageGroupNeedsReview, defaultParams)
		require.NoError(t, err)
		require.Equal(t, 1, result.Count)

		s := result.Sessions[0]
		assert.Equal(t, needsReviewID, s.ID)
		require.NotNil(t, s.LatestScore)
		assert.Equal(t, 88, *s.LatestScore)
		require.NotNil(t, s.ScoringStatus)
		assert.Equal(t, "completed", *s.ScoringStatus)
	})
}

func TestSessionService_FeedbackEdited(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Create a reviewed session via the normal workflow (claim + complete).
	id := seedReviewSession(t, service, "needs_review", "")
	doReview(t, service, id, models.UpdateReviewRequest{Action: "claim", Actor: "alice@test.com"})
	rating := "accurate"
	doReview(t, service, id, models.UpdateReviewRequest{
		Action: "complete", Actor: "alice@test.com", QualityRating: &rating,
	})

	t.Run("false before any feedback update", func(t *testing.T) {
		triage, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed,
			models.TriageGroupParams{Page: 1, PageSize: 20})
		require.NoError(t, err)
		require.Len(t, triage.Sessions, 1)
		assert.False(t, triage.Sessions[0].FeedbackEdited)
		assert.Nil(t, triage.Sessions[0].FeedbackEditedBy)
		assert.Nil(t, triage.Sessions[0].FeedbackEditedAt)

		dash, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		var found bool
		for _, s := range dash.Sessions {
			if s.ID == id {
				found = true
				assert.False(t, s.FeedbackEdited)
				assert.Nil(t, s.FeedbackEditedBy)
				assert.Nil(t, s.FeedbackEditedAt)
			}
		}
		require.True(t, found)

		detail, err := service.GetSessionDetail(ctx, id)
		require.NoError(t, err)
		assert.False(t, detail.FeedbackEdited)
		assert.Nil(t, detail.FeedbackEditedBy)
		assert.Nil(t, detail.FeedbackEditedAt)
	})

	// Perform an update_feedback action.
	newRating := "partially_accurate"
	doReview(t, service, id, models.UpdateReviewRequest{
		Action: "update_feedback", Actor: "alice@test.com", QualityRating: &newRating,
	})

	t.Run("true after feedback update", func(t *testing.T) {
		triage, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed,
			models.TriageGroupParams{Page: 1, PageSize: 20})
		require.NoError(t, err)
		require.Len(t, triage.Sessions, 1)
		assert.True(t, triage.Sessions[0].FeedbackEdited)
		require.NotNil(t, triage.Sessions[0].FeedbackEditedBy)
		assert.Equal(t, "alice@test.com", *triage.Sessions[0].FeedbackEditedBy)
		assert.NotNil(t, triage.Sessions[0].FeedbackEditedAt)

		dash, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		var found bool
		for _, s := range dash.Sessions {
			if s.ID == id {
				found = true
				assert.True(t, s.FeedbackEdited)
				require.NotNil(t, s.FeedbackEditedBy)
				assert.Equal(t, "alice@test.com", *s.FeedbackEditedBy)
				assert.NotNil(t, s.FeedbackEditedAt)
			}
		}
		require.True(t, found)

		detail, err := service.GetSessionDetail(ctx, id)
		require.NoError(t, err)
		assert.True(t, detail.FeedbackEdited)
		require.NotNil(t, detail.FeedbackEditedBy)
		assert.Equal(t, "alice@test.com", *detail.FeedbackEditedBy)
		assert.NotNil(t, detail.FeedbackEditedAt)
	})

	// Second edit by a different user — should reflect the latest editor.
	time.Sleep(10 * time.Millisecond) // ensure distinct created_at
	anotherRating := "inaccurate"
	doReview(t, service, id, models.UpdateReviewRequest{
		Action: "update_feedback", Actor: "bob@test.com", QualityRating: &anotherRating,
	})

	t.Run("shows latest editor after second update by different user", func(t *testing.T) {
		triage, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed,
			models.TriageGroupParams{Page: 1, PageSize: 20})
		require.NoError(t, err)
		require.Len(t, triage.Sessions, 1)
		require.NotNil(t, triage.Sessions[0].FeedbackEditedBy)
		assert.Equal(t, "bob@test.com", *triage.Sessions[0].FeedbackEditedBy)

		dash, err := service.ListSessionsForDashboard(ctx, models.DashboardListParams{
			Page: 1, PageSize: 25, SortBy: "created_at", SortOrder: "desc",
		})
		require.NoError(t, err)
		var found bool
		for _, s := range dash.Sessions {
			if s.ID == id {
				found = true
				require.NotNil(t, s.FeedbackEditedBy)
				assert.Equal(t, "bob@test.com", *s.FeedbackEditedBy)
			}
		}
		require.True(t, found)

		detail, err := service.GetSessionDetail(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, detail.FeedbackEditedBy)
		assert.Equal(t, "bob@test.com", *detail.FeedbackEditedBy)
		assert.NotNil(t, detail.FeedbackEditedAt)
	})
}

func collectIDs(items []models.DashboardSessionItem) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func TestGetTriageGroup_CancelMetadata(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := t.Context()

	id := seedReviewSession(t, service, "reviewed", "alice@example.com")
	reason := "duplicate alert"
	client.AlertSession.UpdateOneID(id).
		SetStatus(alertsession.StatusCancelled).
		SetCancelledBy("alice@example.com").
		SetCancelReason(reason).
		ExecX(ctx)

	result, err := service.GetTriageGroup(ctx, models.TriageGroupReviewed,
		models.TriageGroupParams{Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.NotEmpty(t, result.Sessions)
	var item *models.DashboardSessionItem
	for i := range result.Sessions {
		if result.Sessions[i].ID == id {
			item = &result.Sessions[i]
			break
		}
	}
	require.NotNil(t, item)
	require.NotNil(t, item.CancelledBy)
	assert.Equal(t, "alice@example.com", *item.CancelledBy)
	require.NotNil(t, item.CancelReason)
	assert.Equal(t, reason, *item.CancelReason)
}

func TestGetTriageGroup_SessionIndicators(t *testing.T) {
	client := testdb.NewTestClient(t)
	service := setupTestSessionService(t, client.Client)
	ctx := context.Background()

	// Create a session with full indicator data via seedDashboardSession (creates
	// a completed session with stage + execution), then move it into triage.
	indicatorID := seedDashboardSession(t, client.Client,
		"Indicator test", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	client.AlertSession.UpdateOneID(indicatorID).
		SetReviewStatus(alertsession.ReviewStatusNeedsReview).
		SetLabels([]string{"page"}).
		ExecX(ctx)

	// Look up the stage and execution created by the seed helper.
	stages := client.Stage.Query().Where(stage.SessionID(indicatorID)).AllX(ctx)
	require.Len(t, stages, 1)
	stageID := stages[0].ID

	execs := client.AgentExecution.Query().Where(agentexecution.SessionID(indicatorID)).AllX(ctx)
	require.Len(t, execs, 1)
	parentExecID := execs[0].ID

	// Parallel stage.
	client.Stage.Create().
		SetID(uuid.New().String()).
		SetSessionID(indicatorID).
		SetStageName("parallel-analysis").
		SetStageIndex(2).
		SetExpectedAgentCount(2).
		SetParallelType(stage.ParallelTypeMultiAgent).
		SetStatus(stage.StatusCompleted).
		SaveX(ctx)

	// Sub-agent execution (parent_execution_id set).
	client.AgentExecution.Create().
		SetID(uuid.New().String()).
		SetSessionID(indicatorID).
		SetStageID(stageID).
		SetAgentName("SubAgent").
		SetAgentIndex(1).
		SetLlmBackend(string(config.LLMBackendLangChain)).
		SetStartedAt(time.Now()).
		SetStatus("completed").
		SetParentExecutionID(parentExecID).
		SaveX(ctx)

	// Action stage with actions_executed=true.
	client.Stage.Create().
		SetID(uuid.New().String()).
		SetSessionID(indicatorID).
		SetStageName("remediation").
		SetStageIndex(3).
		SetStageType(stage.StageTypeAction).
		SetActionsExecuted(true).
		SetExpectedAgentCount(1).
		SetStatus(stage.StatusCompleted).
		SaveX(ctx)

	// Post-investigation stage that acted, with one memo URL.
	piStageID := seedTypedStage(t, client.Client, indicatorID, "file-ticket", 4, stage.StageTypePostInvestigation, new(true))
	seedFinalAnalysis(t, client.Client, indicatorID, piStageID, nil, 200, "Filed https://tickets.example/TRIAGE-1")

	// Provider fallback timeline events (×2).
	for i := range 2 {
		client.TimelineEvent.Create().
			SetID(uuid.New().String()).
			SetSessionID(indicatorID).
			SetStageID(stageID).
			SetExecutionID(parentExecID).
			SetSequenceNumber(100 + i).
			SetEventType(timelineevent.EventTypeProviderFallback).
			SetStatus(timelineevent.StatusCompleted).
			SetContent(fmt.Sprintf("Fallback %d", i+1)).
			SaveX(ctx)
	}

	// Chat with 3 user messages.
	chatID := uuid.New().String()
	client.Chat.Create().
		SetID(chatID).
		SetSessionID(indicatorID).
		SetChainID("k8s-analysis").
		SetCreatedBy("test@test.com").
		SaveX(ctx)
	for i := range 3 {
		client.ChatUserMessage.Create().
			SetID(uuid.New().String()).
			SetChatID(chatID).
			SetContent(fmt.Sprintf("message %d", i+1)).
			SetAuthor("test@test.com").
			SaveX(ctx)
	}

	// Post-investigation stage still running: no outcome yet.
	runningID := seedDashboardSession(t, client.Client,
		"Running indicator test", "pod-crash", "k8s-analysis", 100, 50, 150, 0)
	client.AlertSession.UpdateOneID(runningID).
		SetReviewStatus(alertsession.ReviewStatusNeedsReview).
		ExecX(ctx)
	seedTypedStageWithStatus(t, client.Client, runningID, "file-ticket", 2, stage.StageTypePostInvestigation, nil, stage.StatusActive)

	// Plain session with no indicators as control.
	plainID := seedReviewSession(t, service, "needs_review", "")

	result, err := service.GetTriageGroup(ctx, models.TriageGroupNeedsReview,
		models.TriageGroupParams{Page: 1, PageSize: 20})
	require.NoError(t, err)

	var foundIndicator, foundRunning, foundPlain bool
	for _, s := range result.Sessions {
		if s.ID == indicatorID {
			foundIndicator = true
			assert.True(t, s.HasParallelStages, "should detect parallel stages")
			assert.True(t, s.HasSubAgents, "should detect sub-agents")
			assert.True(t, s.HasActionStages, "should detect action stages")
			require.NotNil(t, s.ActionsExecuted)
			assert.True(t, *s.ActionsExecuted, "should report actions were executed")
			assert.True(t, s.HasPostInvestigation, "should detect post-investigation stages")
			assert.True(t, s.PostInvestigationActed, "should report the post-investigation agent acted")
			assert.Equal(t, []string{"https://tickets.example/TRIAGE-1"}, s.PostInvestigationLinks)
			assert.Equal(t, 2, s.ProviderFallbackCount, "should count fallback events")
			assert.Equal(t, 3, s.ChatMessageCount, "should count chat messages")
			assert.Equal(t, []string{"page"}, s.Labels)
		}
		if s.ID == runningID {
			foundRunning = true
			assert.True(t, s.HasPostInvestigation, "should detect the running post-investigation stage")
			assert.False(t, s.PostInvestigationActed, "has no outcome while running")
			assert.True(t, s.PostInvestigationInProgress, "should report the post-investigation stage is in progress")
			assert.Nil(t, s.PostInvestigationLinks)
		}
		if s.ID == plainID {
			foundPlain = true
			assert.False(t, s.HasParallelStages)
			assert.False(t, s.HasSubAgents)
			assert.False(t, s.HasActionStages)
			assert.Nil(t, s.ActionsExecuted)
			assert.False(t, s.HasPostInvestigation)
			assert.False(t, s.PostInvestigationActed)
			assert.False(t, s.PostInvestigationInProgress)
			assert.Nil(t, s.PostInvestigationLinks)
			assert.Equal(t, 0, s.ProviderFallbackCount)
			assert.Equal(t, 0, s.ChatMessageCount)
			assert.Nil(t, s.Labels)
		}
	}
	require.True(t, foundIndicator, "indicator session should be in results")
	require.True(t, foundRunning, "running session should be in results")
	require.True(t, foundPlain, "plain session should be in results")
}
