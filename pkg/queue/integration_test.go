package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent"
	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/ent/alertsession"
	"github.com/codeready-toolchain/tarsy/ent/sessionscore"
	"github.com/codeready-toolchain/tarsy/ent/stage"
	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	tarsyslack "github.com/codeready-toolchain/tarsy/pkg/slack"
	testdb "github.com/codeready-toolchain/tarsy/test/database"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createTestSession creates an alert session in pending status.
func createTestSession(ctx context.Context, t *testing.T, client *ent.Client) *ent.AlertSession {
	t.Helper()
	session, err := client.AlertSession.Create().
		SetID(uuid.New().String()).
		SetAlertData("test alert data").
		SetAgentType("test-agent").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusPending).
		SetAuthor("test-user").
		Save(ctx)
	require.NoError(t, err)
	return session
}

// intTestQueueConfig returns a queue config suitable for integration tests.
func intTestQueueConfig() *config.QueueConfig {
	return &config.QueueConfig{
		WorkerCount:             2,
		MaxConcurrentSessions:   10,
		PollInterval:            100 * time.Millisecond,
		PollIntervalJitter:      0,
		SessionTimeout:          30 * time.Second,
		GracefulShutdownTimeout: 10 * time.Second,
		OrphanDetectionInterval: 1 * time.Second,
		OrphanThreshold:         2 * time.Second,
		HeartbeatInterval:       30 * time.Second,
	}
}

// awaitCondition polls until condition returns true or the timeout elapses.
func awaitCondition(t *testing.T, timeout, interval time.Duration, msg string, condition func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case <-deadline:
			t.Fatalf("timed out: %s", msg)
		default:
			if condition() {
				return
			}
			time.Sleep(interval)
		}
	}
}

// TestForUpdateSkipLockedClaiming tests that a worker can atomically claim a pending session.
func TestForUpdateSkipLockedClaiming(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create a pending session
	session := createTestSession(ctx, t, client)

	// Create worker and claim
	cfg := intTestQueueConfig()
	w := NewWorker("test-worker-0", "test-pod", client, cfg, nil, nil, nil, nil, nil)

	claimed, err := w.claimNextSession(ctx)
	require.NoError(t, err)
	require.NotNil(t, claimed, "worker should claim the pending session")
	assert.Equal(t, session.ID, claimed.ID)
	assert.Equal(t, alertsession.StatusInProgress, claimed.Status)
	require.NotNil(t, claimed.PodID)
	assert.Equal(t, "test-pod", *claimed.PodID)

	// Second claim should return ErrNoSessionsAvailable
	claimed2, err := w.claimNextSession(ctx)
	assert.ErrorIs(t, err, ErrNoSessionsAvailable)
	assert.Nil(t, claimed2, "no more pending sessions should be available")
}

// TestConcurrentClaimsDifferentSessions tests that concurrent workers claim different sessions.
func TestConcurrentClaimsDifferentSessions(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create multiple pending sessions
	sessionIDs := make(map[string]struct{})
	for i := 0; i < 5; i++ {
		s := createTestSession(ctx, t, client)
		sessionIDs[s.ID] = struct{}{}
	}

	// Spawn multiple workers concurrently
	cfg := intTestQueueConfig()
	var mu sync.Mutex
	claimed := make([]string, 0, 5)
	errCh := make(chan error, 5)
	var wg sync.WaitGroup

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			w := NewWorker(fmt.Sprintf("worker-%d", workerID), "test-pod", client, cfg, nil, nil, nil, nil, nil)
			session, err := w.claimNextSession(ctx)
			if err != nil {
				errCh <- fmt.Errorf("worker-%d claim failed: %w", workerID, err)
				return
			}
			if session != nil {
				mu.Lock()
				claimed = append(claimed, session.ID)
				mu.Unlock()
			} else {
				errCh <- fmt.Errorf("worker-%d got nil session without error", workerID)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	// Check for errors from goroutines
	for err := range errCh {
		require.NoError(t, err)
	}

	// All 5 sessions should be claimed, each by exactly one worker (no duplicates)
	assert.Len(t, claimed, 5, "all 5 sessions should be claimed")

	// Verify no duplicates
	seen := make(map[string]struct{})
	for _, id := range claimed {
		_, dup := seen[id]
		assert.False(t, dup, "session %s claimed by multiple workers", id)
		seen[id] = struct{}{}
	}

	// All claimed sessions should be from the original set
	for _, id := range claimed {
		_, ok := sessionIDs[id]
		assert.True(t, ok, "claimed session %s was not in original set", id)
	}
}

// TestOrphanRecovery tests that orphaned sessions are detected and recovered.
func TestOrphanRecovery(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create a session that simulates a crash (in_progress with old heartbeat)
	staleBeat := time.Now().Add(-10 * time.Minute) // Way past orphan threshold
	session, err := client.AlertSession.Create().
		SetID(uuid.New().String()).
		SetAlertData("orphan test data").
		SetAgentType("test-agent").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusInProgress).
		SetPodID("crashed-pod").
		SetLastInteractionAt(staleBeat).
		SetAuthor("test-user").
		Save(ctx)
	require.NoError(t, err)

	// Run orphan detection
	cfg := intTestQueueConfig()
	cfg.OrphanThreshold = 1 * time.Second // Very short for test

	pool := &WorkerPool{
		podID:  "test-pod",
		client: client,
		config: cfg,
	}

	err = pool.detectAndRecoverOrphans(ctx)
	require.NoError(t, err)

	// Verify session is now timed_out
	updated, err := client.AlertSession.Get(ctx, session.ID)
	require.NoError(t, err)
	assert.Equal(t, alertsession.StatusTimedOut, updated.Status)

	// Verify orphan metrics tracked
	pool.orphans.mu.Lock()
	assert.Equal(t, 1, pool.orphans.orphansRecovered)
	pool.orphans.mu.Unlock()
}

// TestStartupOrphanCleanup tests the one-time startup orphan cleanup.
func TestStartupOrphanCleanup(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	podID := "startup-test-pod"

	// Create sessions that belong to this pod
	for i := 0; i < 3; i++ {
		_, err := client.AlertSession.Create().
			SetID(uuid.New().String()).
			SetAlertData("startup orphan data").
			SetAgentType("test-agent").
			SetAlertType("test-alert").
			SetChainID("test-chain").
			SetStatus(alertsession.StatusInProgress).
			SetPodID(podID).
			SetAuthor("test-user").
			Save(ctx)
		require.NoError(t, err)
	}

	// Also create a session for a different pod (should not be affected)
	otherSession, err := client.AlertSession.Create().
		SetID(uuid.New().String()).
		SetAlertData("other pod data").
		SetAgentType("test-agent").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusInProgress).
		SetPodID("other-pod").
		SetAuthor("test-user").
		Save(ctx)
	require.NoError(t, err)

	// Run startup cleanup
	err = CleanupStartupOrphans(ctx, client, podID)
	require.NoError(t, err)

	// Verify this pod's sessions are timed_out (startup orphans are marked as timed_out)
	sessions, err := client.AlertSession.Query().
		Where(alertsession.PodID(podID)).
		All(ctx)
	require.NoError(t, err)
	for _, s := range sessions {
		assert.Equal(t, alertsession.StatusTimedOut, s.Status, "session %s should be timed_out", s.ID)
	}

	// Verify other pod's session is untouched
	other, err := client.AlertSession.Get(ctx, otherSession.ID)
	require.NoError(t, err)
	assert.Equal(t, alertsession.StatusInProgress, other.Status, "other pod's session should be untouched")
}

type stuckScoringIDs struct {
	sessionID string
	scoreID   string
	stageID   string
	execID    string
	eventID   string
}

func seedStuckScoring(ctx context.Context, t *testing.T, client *ent.Client, podID string, scoreStatus sessionscore.Status, startedAt time.Time) stuckScoringIDs {
	t.Helper()

	ids := stuckScoringIDs{
		sessionID: uuid.New().String(),
		scoreID:   uuid.New().String(),
		stageID:   uuid.New().String(),
		execID:    uuid.New().String(),
		eventID:   uuid.New().String(),
	}

	_, err := client.AlertSession.Create().
		SetID(ids.sessionID).
		SetAlertData("stuck scoring").
		SetAgentType("test-agent").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusCompleted).
		SetPodID(podID).
		SetAuthor("test-user").
		Save(ctx)
	require.NoError(t, err)

	_, err = client.Stage.Create().
		SetID(ids.stageID).
		SetSessionID(ids.sessionID).
		SetStageName("Reflection").
		SetStageIndex(1).
		SetExpectedAgentCount(1).
		SetStageType(stage.StageTypeScoring).
		SetStatus(stage.StatusPending).
		Save(ctx)
	require.NoError(t, err)

	_, err = client.AgentExecution.Create().
		SetID(ids.execID).
		SetStageID(ids.stageID).
		SetSessionID(ids.sessionID).
		SetAgentName("ScoringAgent").
		SetAgentIndex(1).
		SetLlmBackend("test").
		SetStatus(agentexecution.StatusActive).
		SetStartedAt(startedAt).
		Save(ctx)
	require.NoError(t, err)

	scoreCreate := client.SessionScore.Create().
		SetID(ids.scoreID).
		SetSessionID(ids.sessionID).
		SetStageID(ids.stageID).
		SetScoreTriggeredBy("auto").
		SetStatus(scoreStatus).
		SetStartedAt(startedAt)
	if scoreStatus == sessionscore.StatusCompleted {
		scoreCreate.SetCompletedAt(startedAt)
	}
	_, err = scoreCreate.Save(ctx)
	require.NoError(t, err)

	_, err = client.TimelineEvent.Create().
		SetID(ids.eventID).
		SetSessionID(ids.sessionID).
		SetStageID(ids.stageID).
		SetExecutionID(ids.execID).
		SetSequenceNumber(1).
		SetEventType(timelineevent.EventTypeLlmResponse).
		SetContent("partial scoring output").
		SetStatus(timelineevent.StatusStreaming).
		Save(ctx)
	require.NoError(t, err)

	return ids
}

func assertOrphanedScoringClosed(ctx context.Context, t *testing.T, client *ent.Client, ids stuckScoringIDs) {
	t.Helper()

	score, err := client.SessionScore.Get(ctx, ids.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusFailed, score.Status)
	require.NotNil(t, score.ErrorMessage)
	assert.Equal(t, orphanedScoringError, *score.ErrorMessage)
	assert.NotNil(t, score.CompletedAt)

	stg, err := client.Stage.Get(ctx, ids.stageID)
	require.NoError(t, err)
	assert.Equal(t, stage.StatusFailed, stg.Status)
	require.NotNil(t, stg.ErrorMessage)
	assert.Equal(t, orphanedScoringError, *stg.ErrorMessage)

	exec, err := client.AgentExecution.Get(ctx, ids.execID)
	require.NoError(t, err)
	assert.Equal(t, agentexecution.StatusFailed, exec.Status)
	require.NotNil(t, exec.ErrorMessage)
	assert.Equal(t, orphanedScoringError, *exec.ErrorMessage)

	event, err := client.TimelineEvent.Get(ctx, ids.eventID)
	require.NoError(t, err)
	assert.Equal(t, timelineevent.StatusTimedOut, event.Status)
}

func TestStartupScoringOrphanCleanup(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	podID := "startup-scoring-pod"
	startedAt := time.Now().Add(-time.Minute)

	stuck := seedStuckScoring(ctx, t, client, podID, sessionscore.StatusInProgress, startedAt)
	pending := seedStuckScoring(ctx, t, client, podID, sessionscore.StatusPending, startedAt)
	otherPod := seedStuckScoring(ctx, t, client, "other-pod", sessionscore.StatusInProgress, startedAt)
	completed := seedStuckScoring(ctx, t, client, podID, sessionscore.StatusCompleted, startedAt)
	deleted := seedStuckScoring(ctx, t, client, podID, sessionscore.StatusInProgress, startedAt)
	_, err := client.AlertSession.UpdateOneID(deleted.sessionID).
		SetDeletedAt(time.Now()).
		Save(ctx)
	require.NoError(t, err)

	// Score row from before stages existed: still failed, with nothing else to close.
	nilStageSessionID := uuid.New().String()
	nilStageScoreID := uuid.New().String()
	_, err = client.AlertSession.Create().
		SetID(nilStageSessionID).
		SetAlertData("score without stage").
		SetAgentType("test-agent").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusCompleted).
		SetPodID(podID).
		SetAuthor("test-user").
		Save(ctx)
	require.NoError(t, err)
	_, err = client.SessionScore.Create().
		SetID(nilStageScoreID).
		SetSessionID(nilStageSessionID).
		SetScoreTriggeredBy("auto").
		SetStatus(sessionscore.StatusInProgress).
		SetStartedAt(startedAt).
		Save(ctx)
	require.NoError(t, err)

	// Open and finished work on the same scoring stage.
	pendingExecID := uuid.New().String()
	_, err = client.AgentExecution.Create().
		SetID(pendingExecID).
		SetStageID(stuck.stageID).
		SetSessionID(stuck.sessionID).
		SetAgentName("ScoringAgent").
		SetAgentIndex(2).
		SetLlmBackend("test").
		SetStatus(agentexecution.StatusPending).
		Save(ctx)
	require.NoError(t, err)
	completedExecID := uuid.New().String()
	_, err = client.AgentExecution.Create().
		SetID(completedExecID).
		SetStageID(stuck.stageID).
		SetSessionID(stuck.sessionID).
		SetAgentName("ScoringAgent").
		SetAgentIndex(3).
		SetLlmBackend("test").
		SetStatus(agentexecution.StatusCompleted).
		SetCompletedAt(startedAt).
		SetErrorMessage("already finished").
		Save(ctx)
	require.NoError(t, err)
	completedEventID := uuid.New().String()
	_, err = client.TimelineEvent.Create().
		SetID(completedEventID).
		SetSessionID(stuck.sessionID).
		SetStageID(stuck.stageID).
		SetExecutionID(stuck.execID).
		SetSequenceNumber(2).
		SetEventType(timelineevent.EventTypeLlmThinking).
		SetContent("finished thought").
		SetStatus(timelineevent.StatusCompleted).
		Save(ctx)
	require.NoError(t, err)

	// A streaming event on a finished stage of the stuck session must stay put.
	otherEventID := uuid.New().String()
	otherStageID := uuid.New().String()
	_, err = client.Stage.Create().
		SetID(otherStageID).
		SetSessionID(stuck.sessionID).
		SetStageName("Investigation").
		SetStageIndex(0).
		SetExpectedAgentCount(1).
		SetStageType(stage.StageTypeInvestigation).
		SetStatus(stage.StatusCompleted).
		Save(ctx)
	require.NoError(t, err)
	_, err = client.TimelineEvent.Create().
		SetID(otherEventID).
		SetSessionID(stuck.sessionID).
		SetStageID(otherStageID).
		SetSequenceNumber(1).
		SetEventType(timelineevent.EventTypeLlmResponse).
		SetContent("finished stage").
		SetStatus(timelineevent.StatusStreaming).
		Save(ctx)
	require.NoError(t, err)

	// Stage already terminal: fail the score, leave the stage and its open work alone.
	finishedStage := seedStuckScoring(ctx, t, client, podID, sessionscore.StatusInProgress, startedAt)
	_, err = client.Stage.UpdateOneID(finishedStage.stageID).
		SetStatus(stage.StatusCompleted).
		SetCompletedAt(startedAt).
		Save(ctx)
	require.NoError(t, err)

	err = CleanupStartupScoringOrphans(ctx, client, podID)
	require.NoError(t, err)

	assertOrphanedScoringClosed(ctx, t, client, stuck)
	assertOrphanedScoringClosed(ctx, t, client, pending)

	pendingExec, err := client.AgentExecution.Get(ctx, pendingExecID)
	require.NoError(t, err)
	assert.Equal(t, agentexecution.StatusFailed, pendingExec.Status)

	completedExec, err := client.AgentExecution.Get(ctx, completedExecID)
	require.NoError(t, err)
	assert.Equal(t, agentexecution.StatusCompleted, completedExec.Status)
	require.NotNil(t, completedExec.ErrorMessage)
	assert.Equal(t, "already finished", *completedExec.ErrorMessage)

	completedEvent, err := client.TimelineEvent.Get(ctx, completedEventID)
	require.NoError(t, err)
	assert.Equal(t, timelineevent.StatusCompleted, completedEvent.Status)

	untouchedEvent, err := client.TimelineEvent.Get(ctx, otherEventID)
	require.NoError(t, err)
	assert.Equal(t, timelineevent.StatusStreaming, untouchedEvent.Status)

	otherScore, err := client.SessionScore.Get(ctx, otherPod.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusInProgress, otherScore.Status)

	completedScore, err := client.SessionScore.Get(ctx, completed.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusCompleted, completedScore.Status)
	assert.Nil(t, completedScore.ErrorMessage)

	completedStage, err := client.Stage.Get(ctx, completed.stageID)
	require.NoError(t, err)
	assert.Equal(t, stage.StatusPending, completedStage.Status)

	deletedScore, err := client.SessionScore.Get(ctx, deleted.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusInProgress, deletedScore.Status)

	nilStageScore, err := client.SessionScore.Get(ctx, nilStageScoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusFailed, nilStageScore.Status)
	require.NotNil(t, nilStageScore.ErrorMessage)
	assert.Equal(t, orphanedScoringError, *nilStageScore.ErrorMessage)

	finishedScore, err := client.SessionScore.Get(ctx, finishedStage.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusFailed, finishedScore.Status)
	finishedStg, err := client.Stage.Get(ctx, finishedStage.stageID)
	require.NoError(t, err)
	assert.Equal(t, stage.StatusCompleted, finishedStg.Status)
	assert.Nil(t, finishedStg.ErrorMessage)
	finishedExec, err := client.AgentExecution.Get(ctx, finishedStage.execID)
	require.NoError(t, err)
	assert.Equal(t, agentexecution.StatusActive, finishedExec.Status)
	finishedEvent, err := client.TimelineEvent.Get(ctx, finishedStage.eventID)
	require.NoError(t, err)
	assert.Equal(t, timelineevent.StatusStreaming, finishedEvent.Status)
}

func TestStaleScoringRecovery(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	staleAt := time.Now().Add(-scoringTimeout - time.Minute)
	stale := seedStuckScoring(ctx, t, client, "any-pod", sessionscore.StatusInProgress, staleAt)
	stalePending := seedStuckScoring(ctx, t, client, "any-pod", sessionscore.StatusPending, staleAt)
	fresh := seedStuckScoring(ctx, t, client, "any-pod", sessionscore.StatusInProgress, time.Now())
	deleted := seedStuckScoring(ctx, t, client, "any-pod", sessionscore.StatusInProgress, staleAt)
	_, err := client.AlertSession.UpdateOneID(deleted.sessionID).
		SetDeletedAt(time.Now()).
		Save(ctx)
	require.NoError(t, err)

	pool := &WorkerPool{
		podID:  "test-pod",
		client: client,
		config: intTestQueueConfig(),
	}

	err = pool.detectAndRecoverOrphans(ctx)
	require.NoError(t, err)

	assertOrphanedScoringClosed(ctx, t, client, stale)
	assertOrphanedScoringClosed(ctx, t, client, stalePending)

	freshScore, err := client.SessionScore.Get(ctx, fresh.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusInProgress, freshScore.Status)

	freshStage, err := client.Stage.Get(ctx, fresh.stageID)
	require.NoError(t, err)
	assert.Equal(t, stage.StatusPending, freshStage.Status)

	deletedScore, err := client.SessionScore.Get(ctx, deleted.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusInProgress, deletedScore.Status)
}

func TestMarkOrphanedScoringFailedLeavesTerminalScore(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	ids := seedStuckScoring(ctx, t, client, "pod", sessionscore.StatusInProgress, time.Now().Add(-time.Minute))
	loaded, err := client.SessionScore.Get(ctx, ids.scoreID)
	require.NoError(t, err)

	completedAt := time.Now()
	_, err = client.SessionScore.UpdateOneID(ids.scoreID).
		SetStatus(sessionscore.StatusCompleted).
		SetCompletedAt(completedAt).
		SetTotalScore(80).
		Save(ctx)
	require.NoError(t, err)

	updated, err := markOrphanedScoringFailed(ctx, client, loaded)
	require.NoError(t, err)
	assert.False(t, updated)

	score, err := client.SessionScore.Get(ctx, ids.scoreID)
	require.NoError(t, err)
	assert.Equal(t, sessionscore.StatusCompleted, score.Status)
	assert.Nil(t, score.ErrorMessage)
	require.NotNil(t, score.TotalScore)
	assert.Equal(t, 80, *score.TotalScore)

	stg, err := client.Stage.Get(ctx, ids.stageID)
	require.NoError(t, err)
	assert.Equal(t, stage.StatusPending, stg.Status)

	exec, err := client.AgentExecution.Get(ctx, ids.execID)
	require.NoError(t, err)
	assert.Equal(t, agentexecution.StatusActive, exec.Status)

	event, err := client.TimelineEvent.Get(ctx, ids.eventID)
	require.NoError(t, err)
	assert.Equal(t, timelineevent.StatusStreaming, event.Status)
}

// mockExecutor counts executions and tracks which sessions were processed.
type mockExecutor struct {
	processed  atomic.Int64
	sessions   sync.Map // string → struct{}
	inProgress atomic.Int64
	releaseCh  chan struct{} // optional: blocks execution until closed
}

func (m *mockExecutor) Execute(ctx context.Context, session *ent.AlertSession) *ExecutionResult {
	m.processed.Add(1)
	if session != nil {
		m.sessions.Store(session.ID, struct{}{})
	}

	// Track in-progress sessions
	m.inProgress.Add(1)
	defer m.inProgress.Add(-1)

	// If releaseCh is set, block until it's closed (for deterministic tests)
	if m.releaseCh != nil {
		select {
		case <-m.releaseCh:
			// Released, continue
		case <-ctx.Done():
			return &ExecutionResult{
				Status: alertsession.StatusCancelled,
				Error:  ctx.Err(),
			}
		}
	} else {
		// Default behavior: simulate short processing
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return &ExecutionResult{
				Status: alertsession.StatusCancelled,
				Error:  ctx.Err(),
			}
		}
	}

	return &ExecutionResult{
		Status:           alertsession.StatusCompleted,
		FinalAnalysis:    "Mock analysis",
		ExecutiveSummary: "Mock summary",
	}
}

// TestPoolEndToEndWithMockExecutor tests the full worker pool lifecycle.
func TestPoolEndToEndWithMockExecutor(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create pending sessions
	for i := 0; i < 3; i++ {
		createTestSession(ctx, t, client)
	}

	// Create pool with mock executor
	cfg := intTestQueueConfig()
	cfg.WorkerCount = 2
	cfg.PollInterval = 50 * time.Millisecond

	executor := &mockExecutor{}
	pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

	err := pool.Start(ctx)
	require.NoError(t, err)

	// Wait for sessions to be processed
	awaitCondition(t, 10*time.Second, 100*time.Millisecond,
		fmt.Sprintf("waiting for sessions to be processed, processed: %d", executor.processed.Load()),
		func() bool { return executor.processed.Load() >= 3 })

	// Stop the pool gracefully
	pool.Stop()

	// All sessions should be completed
	sessions, err := client.AlertSession.Query().
		Where(alertsession.StatusEQ(alertsession.StatusCompleted)).
		All(ctx)
	require.NoError(t, err)
	assert.Len(t, sessions, 3, "all 3 sessions should be completed")

	// Health should show all workers
	health := pool.Health()
	assert.Equal(t, 2, health.TotalWorkers)
}

// TestCapacityLimits tests that the global max concurrent limit is enforced.
func TestCapacityLimits(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create multiple pending sessions
	for i := 0; i < 5; i++ {
		createTestSession(ctx, t, client)
	}

	// Configure pool: use 2 workers matching MaxConcurrentSessions to avoid races
	cfg := intTestQueueConfig()
	cfg.WorkerCount = 2           // Match MaxConcurrentSessions to avoid startup races
	cfg.MaxConcurrentSessions = 2 // Global limit
	cfg.PollInterval = 50 * time.Millisecond
	cfg.OrphanDetectionInterval = 1 * time.Hour // Disable orphan detection during test

	// Mock executor with release channel for deterministic control
	releaseCh := make(chan struct{})
	executor := &mockExecutor{
		releaseCh: releaseCh,
	}
	pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

	err := pool.Start(ctx)
	require.NoError(t, err)

	// Wait until exactly MaxConcurrentSessions sessions are in progress
	awaitCondition(t, 5*time.Second, 10*time.Millisecond,
		fmt.Sprintf("waiting for %d sessions in progress, got: %d", cfg.MaxConcurrentSessions, executor.inProgress.Load()),
		func() bool { return executor.inProgress.Load() == int64(cfg.MaxConcurrentSessions) })

	// Give the system a moment to stabilize
	time.Sleep(100 * time.Millisecond)

	// Verify exactly MaxConcurrentSessions are in progress (no races with 2 workers)
	assert.Equal(t, int64(cfg.MaxConcurrentSessions), executor.inProgress.Load(),
		"should have exactly MaxConcurrentSessions in progress")

	// Verify the database also shows MaxConcurrentSessions in_progress
	dbInProgress, err := client.AlertSession.Query().
		Where(alertsession.StatusEQ(alertsession.StatusInProgress)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, cfg.MaxConcurrentSessions, dbInProgress, "DB should show MaxConcurrentSessions in_progress")

	// Release executions to complete
	close(releaseCh)

	// Wait for first batch to complete
	awaitCondition(t, 5*time.Second, 10*time.Millisecond,
		fmt.Sprintf("waiting for first batch to complete, in_progress: %d", executor.inProgress.Load()),
		func() bool { return executor.inProgress.Load() == 0 })

	// Workers should now claim remaining sessions (3 more)
	// Wait for all 5 sessions to be processed
	awaitCondition(t, 5*time.Second, 50*time.Millisecond,
		fmt.Sprintf("waiting for all sessions to be processed, processed: %d", executor.processed.Load()),
		func() bool { return executor.processed.Load() >= 5 })

	// Stop the pool
	pool.Stop()

	// Verify all 5 sessions completed
	completedCount, err := client.AlertSession.Query().
		Where(alertsession.StatusEQ(alertsession.StatusCompleted)).
		Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 5, completedCount, "all 5 sessions should complete")
}

// TestHeartbeatUpdates tests that heartbeats update last_interaction_at.
func TestHeartbeatUpdates(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()

	// Create a pending session
	session := createTestSession(ctx, t, client)

	// Configure pool with short heartbeat interval and blocking executor
	cfg := intTestQueueConfig()
	cfg.WorkerCount = 1
	cfg.PollInterval = 50 * time.Millisecond
	cfg.HeartbeatInterval = 100 * time.Millisecond // Short interval for testing

	// Mock executor that blocks until released (to keep session in_progress)
	releaseCh := make(chan struct{})
	executor := &mockExecutor{
		releaseCh: releaseCh,
	}
	pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

	err := pool.Start(ctx)
	require.NoError(t, err)

	// Wait for session to be claimed
	awaitCondition(t, 5*time.Second, 10*time.Millisecond,
		"waiting for session to be claimed",
		func() bool {
			s, err := client.AlertSession.Get(ctx, session.ID)
			require.NoError(t, err)
			return s.Status == alertsession.StatusInProgress && s.LastInteractionAt != nil
		})

	// Get initial last_interaction_at
	s1, err := client.AlertSession.Get(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, alertsession.StatusInProgress, s1.Status)
	require.NotNil(t, s1.LastInteractionAt)
	initialTime := *s1.LastInteractionAt

	// Poll until the heartbeat updates last_interaction_at (interval is 100ms)
	awaitCondition(t, 5*time.Second, 50*time.Millisecond,
		"waiting for heartbeat to update last_interaction_at",
		func() bool {
			s, err := client.AlertSession.Get(ctx, session.ID)
			if err != nil {
				return false
			}
			return s.LastInteractionAt != nil && s.LastInteractionAt.After(initialTime)
		})

	s2, err := client.AlertSession.Get(ctx, session.ID)
	require.NoError(t, err)
	require.Equal(t, alertsession.StatusInProgress, s2.Status, "session should still be in progress")

	// Release executor and stop pool
	close(releaseCh)
	pool.Stop()
}

// nilExecutor returns a nil *ExecutionResult for testing the nil-guard.
type nilExecutor struct {
	blockUntilCtxDone bool
	processed         atomic.Int64
}

func (e *nilExecutor) Execute(ctx context.Context, _ *ent.AlertSession) *ExecutionResult {
	e.processed.Add(1)
	if e.blockUntilCtxDone {
		<-ctx.Done()
	}
	return nil
}

// TestNilExecutionResultGuard tests that a nil *ExecutionResult from
// SessionExecutor.Execute does not panic and is translated into the correct
// terminal status.
func TestNilExecutionResultGuard(t *testing.T) {
	t.Run("nil result without context error marks session failed", func(t *testing.T) {
		dbClient := testdb.NewTestClient(t)
		client := dbClient.Client
		ctx := context.Background()

		session := createTestSession(ctx, t, client)

		cfg := intTestQueueConfig()
		cfg.WorkerCount = 1
		cfg.PollInterval = 50 * time.Millisecond

		executor := &nilExecutor{blockUntilCtxDone: false}
		pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

		require.NoError(t, pool.Start(ctx))

		// Wait for processing
		awaitCondition(t, 5*time.Second, 50*time.Millisecond,
			"waiting for session to be processed",
			func() bool { return executor.processed.Load() >= 1 })

		pool.Stop()

		updated, err := client.AlertSession.Get(ctx, session.ID)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusFailed, updated.Status)
		require.NotNil(t, updated.ErrorMessage)
		assert.Contains(t, *updated.ErrorMessage, "executor returned nil result")
	})

	t.Run("nil result with deadline exceeded marks session timed_out", func(t *testing.T) {
		dbClient := testdb.NewTestClient(t)
		client := dbClient.Client
		ctx := context.Background()

		session := createTestSession(ctx, t, client)

		cfg := intTestQueueConfig()
		cfg.WorkerCount = 1
		cfg.PollInterval = 50 * time.Millisecond
		cfg.SessionTimeout = 200 * time.Millisecond

		executor := &nilExecutor{blockUntilCtxDone: true}
		pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

		require.NoError(t, pool.Start(ctx))

		// Wait for processing (must exceed the 200ms timeout)
		awaitCondition(t, 5*time.Second, 50*time.Millisecond,
			"waiting for session to be processed",
			func() bool { return executor.processed.Load() >= 1 })

		// Poll until the worker persists the terminal status
		awaitCondition(t, 5*time.Second, 20*time.Millisecond,
			"waiting for session to reach timed_out status",
			func() bool {
				s, err := client.AlertSession.Get(ctx, session.ID)
				return err == nil && s.Status == alertsession.StatusTimedOut
			})
		pool.Stop()

		updated, err := client.AlertSession.Get(ctx, session.ID)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusTimedOut, updated.Status)
		require.NotNil(t, updated.ErrorMessage)
		assert.Contains(t, *updated.ErrorMessage, "timed out")
		assert.Contains(t, *updated.ErrorMessage, "200ms")
	})

	t.Run("nil result with cancellation marks session cancelled", func(t *testing.T) {
		dbClient := testdb.NewTestClient(t)
		client := dbClient.Client
		ctx := context.Background()

		session := createTestSession(ctx, t, client)

		cfg := intTestQueueConfig()
		cfg.WorkerCount = 1
		cfg.PollInterval = 50 * time.Millisecond
		cfg.SessionTimeout = 30 * time.Second // Long timeout so cancellation wins

		executor := &nilExecutor{blockUntilCtxDone: true}
		pool := NewWorkerPool("test-pod", client, cfg, executor, nil, nil, nil)

		require.NoError(t, pool.Start(ctx))

		// Wait for session to be claimed (in_progress)
		awaitCondition(t, 5*time.Second, 10*time.Millisecond,
			"waiting for session to be claimed",
			func() bool {
				s, err := client.AlertSession.Get(ctx, session.ID)
				require.NoError(t, err)
				return s.Status == alertsession.StatusInProgress
			})

		// Cancel the session via the pool (simulates API-triggered cancellation).
		// Retry because there's a window between the DB status becoming
		// in_progress (claimNextSession) and the session being registered in
		// the pool's in-memory cancel map (RegisterSession).
		awaitCondition(t, 5*time.Second, 10*time.Millisecond,
			"CancelSession should find the active session",
			func() bool { return pool.CancelSession(session.ID) })

		// Wait for the executor to finish and status to be persisted
		awaitCondition(t, 5*time.Second, 50*time.Millisecond,
			"waiting for session to reach terminal status",
			func() bool {
				s, err := client.AlertSession.Get(ctx, session.ID)
				require.NoError(t, err)
				return s.Status == alertsession.StatusCancelled
			})

		pool.Stop()

		updated, err := client.AlertSession.Get(ctx, session.ID)
		require.NoError(t, err)
		assert.Equal(t, alertsession.StatusCancelled, updated.Status)
	})
}

func TestUpdateSessionTerminalStatus_ReviewInit(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := context.Background()
	cfg := intTestQueueConfig()

	t.Run("completed sets review_status to needs_review", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		statusUpdated, reviewInit, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status:        alertsession.StatusCompleted,
			FinalAnalysis: "done",
		})
		require.NoError(t, err)
		assert.True(t, statusUpdated, "terminal status CAS should succeed")
		assert.True(t, reviewInit, "review_status should be initialized")

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Equal(t, alertsession.StatusCompleted, updated.Status)
		require.NotNil(t, updated.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusNeedsReview, *updated.ReviewStatus)
		assert.Nil(t, updated.ReviewedAt)
	})

	t.Run("nil labels leaves column null", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status:        alertsession.StatusCompleted,
			FinalAnalysis: "done",
		})
		require.NoError(t, err)

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Nil(t, updated.Labels)
	})

	t.Run("empty labels slice writes json array", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		empty := []string{}
		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status:        alertsession.StatusCompleted,
			FinalAnalysis: "done",
			Labels:        &empty,
		})
		require.NoError(t, err)

		updated := client.AlertSession.GetX(ctx, session.ID)
		require.NotNil(t, updated.Labels)
		assert.Empty(t, updated.Labels)
	})

	t.Run("canonical labels are persisted", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		labels := []string{"page"}
		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status:        alertsession.StatusCompleted,
			FinalAnalysis: "done",
			Labels:        &labels,
		})
		require.NoError(t, err)

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Equal(t, []string{"page"}, updated.Labels)
	})

	t.Run("session fields three-state persist", func(t *testing.T) {
		cases := []struct {
			name   string
			fields map[string][]string
		}{
			{name: "nil leaves column null", fields: nil},
			{name: "empty map writes an empty object", fields: map[string][]string{}},
			{name: "values are persisted", fields: map[string][]string{"hosts": {"node-17", "node-18"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				session := createTestSession(ctx, t, client)
				client.AlertSession.UpdateOneID(session.ID).
					SetStatus(alertsession.StatusInProgress).
					SetStartedAt(time.Now()).
					ExecX(ctx)

				w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
				_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
					Status:        alertsession.StatusCompleted,
					FinalAnalysis: "done",
					Fields:        tc.fields,
				})
				require.NoError(t, err)

				var raw *string
				require.NoError(t, dbClient.DB().QueryRowContext(ctx,
					`SELECT fields::text FROM alert_sessions WHERE session_id = $1`, session.ID).Scan(&raw))
				switch {
				case tc.fields == nil:
					assert.Nil(t, raw)
				case len(tc.fields) == 0:
					require.NotNil(t, raw)
					assert.Equal(t, "{}", *raw)
				default:
					updated := client.AlertSession.GetX(ctx, session.ID)
					assert.Equal(t, tc.fields, updated.Fields)
				}
			})
		}
	})

	t.Run("cancelled sets review_status to reviewed with nil quality_rating", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCancelling).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		statusUpdated, reviewInit, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status: alertsession.StatusCancelled,
			Error:  fmt.Errorf("user cancelled"),
		})
		require.NoError(t, err)
		assert.True(t, statusUpdated)
		assert.True(t, reviewInit)

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Equal(t, alertsession.StatusCancelled, updated.Status)
		require.NotNil(t, updated.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusReviewed, *updated.ReviewStatus)
		assert.NotNil(t, updated.ReviewedAt)
		assert.Nil(t, updated.QualityRating)
		assert.Nil(t, updated.ErrorMessage)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, systemCancelledBy, *updated.CancelledBy)
		require.NotNil(t, updated.CancelReason)
		assert.Equal(t, systemCancelReason, *updated.CancelReason)
	})

	t.Run("cancelled does not clobber existing cancel metadata", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCancelling).
			SetStartedAt(time.Now()).
			SetCancelledBy("alice@example.com").
			SetCancelReason("duplicate alert").
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status: alertsession.StatusCancelled,
			Error:  context.Canceled,
		})
		require.NoError(t, err)

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Equal(t, alertsession.StatusCancelled, updated.Status)
		assert.Nil(t, updated.ErrorMessage)
		require.NotNil(t, updated.CancelledBy)
		assert.Equal(t, "alice@example.com", *updated.CancelledBy)
		require.NotNil(t, updated.CancelReason)
		assert.Equal(t, "duplicate alert", *updated.CancelReason)
	})

	t.Run("idempotent: skips if review_status already set", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			SetReviewStatus(alertsession.ReviewStatusInProgress).
			SetAssignee("alice@test.com").
			SetAssignedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		statusUpdated, reviewInit, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status: alertsession.StatusCompleted,
		})
		require.NoError(t, err)
		assert.True(t, statusUpdated, "terminal status CAS should succeed")
		assert.False(t, reviewInit, "review_status was already set, should not re-init")

		updated := client.AlertSession.GetX(ctx, session.ID)
		require.NotNil(t, updated.ReviewStatus)
		assert.Equal(t, alertsession.ReviewStatusInProgress, *updated.ReviewStatus, "existing review_status should be preserved")
		assert.Nil(t, updated.CancelledBy)
	})

	t.Run("timed_out is not attributed as a cancel", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusInProgress).
			SetStartedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		_, _, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status: alertsession.StatusTimedOut,
			Error:  fmt.Errorf("session timed out"),
		})
		require.NoError(t, err)

		updated := client.AlertSession.GetX(ctx, session.ID)
		assert.Equal(t, alertsession.StatusTimedOut, updated.Status)
		require.NotNil(t, updated.ErrorMessage)
		assert.Equal(t, "session timed out", *updated.ErrorMessage)
		assert.Nil(t, updated.CancelledBy)
		assert.Nil(t, updated.CancelReason)
	})

	t.Run("no-op when session not in active state", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCompleted).
			SetStartedAt(time.Now()).
			SetCompletedAt(time.Now()).
			ExecX(ctx)

		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, nil)
		statusUpdated, reviewInit, err := w.updateSessionTerminalStatus(ctx, session, &ExecutionResult{
			Status: alertsession.StatusFailed,
		})
		require.NoError(t, err)
		assert.False(t, statusUpdated, "status CAS should fail for already-terminal session")
		assert.False(t, reviewInit)
	})
}

func TestWorker_NotifySlackTerminal_ReloadsCancelMetadata(t *testing.T) {
	dbClient := testdb.NewTestClient(t)
	client := dbClient.Client
	ctx := t.Context()
	cfg := intTestQueueConfig()

	t.Run("reloads actor from db and omits ErrorMessage", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		client.AlertSession.UpdateOneID(session.ID).
			SetStatus(alertsession.StatusCancelling).
			SetCancelledBy("alice@example.com").
			SetCancelReason("duplicate alert").
			ExecX(ctx)

		stale := *session
		require.Nil(t, stale.CancelledBy)

		svc, posts := newCapturingSlackService(t)
		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, svc)
		w.notifySlackTerminal(ctx, &stale, &ExecutionResult{
			Status: alertsession.StatusCancelled,
			Error:  context.Canceled,
		}, "1700000000.000001")

		require.Len(t, posts(), 1)
		body := posts()[0]
		assert.Contains(t, body, "Analysis Cancelled")
		assert.Contains(t, body, "Cancelled by alice@example.com: duplicate alert")
		assert.NotContains(t, body, "*Error:*")
		assert.NotContains(t, body, "context canceled")
	})

	t.Run("failed still posts ErrorMessage", func(t *testing.T) {
		session := createTestSession(ctx, t, client)
		svc, posts := newCapturingSlackService(t)
		w := NewWorker("test-worker", "test-pod", client, cfg, nil, nil, nil, nil, svc)
		w.notifySlackTerminal(ctx, session, &ExecutionResult{
			Status: alertsession.StatusFailed,
			Error:  fmt.Errorf("timeout waiting for LLM"),
		}, "1700000000.000001")

		require.Len(t, posts(), 1)
		body := posts()[0]
		assert.Contains(t, body, "Analysis Failed")
		assert.Contains(t, body, "*Error:*")
		assert.Contains(t, body, "timeout waiting for LLM")
	})
}

func newCapturingSlackService(t *testing.T) (*tarsyslack.Service, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		posts = append(posts, r.FormValue("blocks"))
		n := len(posts)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"ts": fmt.Sprintf("1234567890.%06d", n),
		})
	}))
	t.Cleanup(srv.Close)

	apiClient := tarsyslack.NewClientWithAPIURL("xoxb-test", "C99TEST", srv.URL+"/")
	return tarsyslack.NewServiceWithClient(apiClient, "https://dash.example.com"), func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(posts))
		copy(out, posts)
		return out
	}
}
