package queue

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent"
	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/ent/alertsession"
	"github.com/codeready-toolchain/tarsy/ent/llminteraction"
	"github.com/codeready-toolchain/tarsy/ent/stage"
	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/events"
	"github.com/codeready-toolchain/tarsy/pkg/memory"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	util "github.com/codeready-toolchain/tarsy/test/util"
)

// ────────────────────────────────────────────────────────────
// Mock LLM client for integration tests
// ────────────────────────────────────────────────────────────

type mockLLMResponse struct {
	chunks []agent.Chunk
	err    error
}

type mockLLMClient struct {
	mu        sync.Mutex
	responses []mockLLMResponse
	callCount int
	// capturedInputs stores all GenerateInput received (nil by default; set capture=true to enable)
	capturedInputs []*agent.GenerateInput
	capture        bool
}

func (m *mockLLMClient) Generate(_ context.Context, input *agent.GenerateInput) (<-chan agent.Chunk, error) {
	m.mu.Lock()
	if m.capture {
		m.capturedInputs = append(m.capturedInputs, input)
	}

	idx := m.callCount
	m.callCount++
	m.mu.Unlock()

	if idx >= len(m.responses) {
		return nil, fmt.Errorf("no more mock responses (call %d)", idx+1)
	}

	r := m.responses[idx]
	if r.err != nil {
		return nil, r.err
	}

	ch := make(chan agent.Chunk, len(r.chunks))
	for _, c := range r.chunks {
		ch <- c
	}
	close(ch)
	return ch, nil
}

func (m *mockLLMClient) Close() error { return nil }

// ────────────────────────────────────────────────────────────
// Mock event publisher for tracking stage events
// ────────────────────────────────────────────────────────────

type testEventPublisher struct {
	mu                       sync.Mutex
	stageStatuses            []events.StageStatusPayload
	sessionStatuses          []events.SessionStatusPayload
	timelineCreated          []events.TimelineCreatedPayload
	executionStatuses        []events.ExecutionStatusPayload
	postInvestigationUpdates []events.SessionPostInvestigationUpdatedPayload
}

func (p *testEventPublisher) PublishTimelineCreated(_ context.Context, _ string, payload events.TimelineCreatedPayload) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.timelineCreated = append(p.timelineCreated, payload)
	return nil
}

func (p *testEventPublisher) PublishTimelineCompleted(_ context.Context, _ string, _ events.TimelineCompletedPayload) error {
	return nil
}

func (p *testEventPublisher) PublishStreamChunk(_ context.Context, _ string, _ events.StreamChunkPayload) error {
	return nil
}

func (p *testEventPublisher) PublishSessionStatus(_ context.Context, _ string, payload events.SessionStatusPayload) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessionStatuses = append(p.sessionStatuses, payload)
	return nil
}

func (p *testEventPublisher) PublishStageStatus(_ context.Context, _ string, payload events.StageStatusPayload) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stageStatuses = append(p.stageStatuses, payload)
	return nil
}

func (p *testEventPublisher) PublishChatCreated(_ context.Context, _ string, _ events.ChatCreatedPayload) error {
	return nil
}

func (p *testEventPublisher) PublishInteractionCreated(_ context.Context, _ string, _ events.InteractionCreatedPayload) error {
	return nil
}

func (p *testEventPublisher) PublishSessionProgress(_ context.Context, _ events.SessionProgressPayload) error {
	return nil
}

func (p *testEventPublisher) PublishExecutionProgress(_ context.Context, _ string, _ events.ExecutionProgressPayload) error {
	return nil
}
func (p *testEventPublisher) PublishExecutionStatus(_ context.Context, _ string, payload events.ExecutionStatusPayload) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.executionStatuses = append(p.executionStatuses, payload)
	return nil
}

func (p *testEventPublisher) PublishReviewStatus(_ context.Context, _ string, _ events.ReviewStatusPayload) error {
	return nil
}

func (p *testEventPublisher) PublishSessionScoreUpdated(_ context.Context, _ string, _ events.SessionScoreUpdatedPayload) error {
	return nil
}

func (p *testEventPublisher) PublishSessionPostInvestigationUpdated(_ context.Context, _ string, payload events.SessionPostInvestigationUpdatedPayload) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.postInvestigationUpdates = append(p.postInvestigationUpdates, payload)
	return nil
}

// getPostInvestigationUpdates returns a thread-safe copy of the captured
// session.post_investigation_updated events.
func (p *testEventPublisher) getPostInvestigationUpdates() []events.SessionPostInvestigationUpdatedPayload {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]events.SessionPostInvestigationUpdatedPayload(nil), p.postInvestigationUpdates...)
}

// hasStageStatus checks if a stage with the given name has the given status (thread-safe).
func (p *testEventPublisher) hasStageStatus(stageName, status string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.stageStatuses {
		if s.StageName == stageName && s.Status == status {
			return true
		}
	}
	return false
}

// getExecutionStatuses returns a thread-safe copy of the captured execution.status events.
func (p *testEventPublisher) getExecutionStatuses() []events.ExecutionStatusPayload {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]events.ExecutionStatusPayload, len(p.executionStatuses))
	copy(out, p.executionStatuses)
	return out
}

// filterExecutionStatuses returns execution.status events matching the given status.
func (p *testEventPublisher) filterExecutionStatuses(status string) []events.ExecutionStatusPayload {
	all := p.getExecutionStatuses()
	var filtered []events.ExecutionStatusPayload
	for _, es := range all {
		if es.Status == status {
			filtered = append(filtered, es)
		}
	}
	return filtered
}

// fixedEmbedder always returns the same vector — used for deterministic memory tests.
type fixedEmbedder struct {
	vec []float32
}

func (f *fixedEmbedder) Embed(_ context.Context, _ string, _ memory.EmbeddingTask) ([]float32, error) {
	return f.vec, nil
}

// ────────────────────────────────────────────────────────────
// Test helpers
// ────────────────────────────────────────────────────────────

// testConfig builds a minimal config with the given chain.
func testConfig(chainID string, chain *config.ChainConfig) *config.Config {
	maxIter := 1
	return &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"TestAgent": {
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameSynthesis: {
				Type:          config.AgentTypeSynthesis,
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type:       config.AgentTypeExecSummary,
				LLMBackend: config.LLMBackendLangChain,
			},
			config.AgentNameCompose: {
				Type:       config.AgentTypeCompose,
				LLMBackend: config.LLMBackendLangChain,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry: config.NewChainRegistry(map[string]*config.ChainConfig{
			chainID: chain,
		}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}
}

// createExecutorTestSession inserts an in_progress session in the DB.
func createExecutorTestSession(t *testing.T, client *ent.Client, chainID string) *ent.AlertSession {
	t.Helper()
	sessionID := uuid.New().String()
	session, err := client.AlertSession.Create().
		SetID(sessionID).
		SetAlertData("Test alert data").
		SetAgentType("test").
		SetAlertType("test-alert").
		SetChainID(chainID).
		SetStatus(alertsession.StatusInProgress).
		SetAuthor("test").
		Save(context.Background())
	require.NoError(t, err)
	return session
}

// ────────────────────────────────────────────────────────────
// Integration tests
// ────────────────────────────────────────────────────────────

func TestExecutor_SingleStageChain(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// LLM returns a final answer immediately
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Everything is healthy."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Everything is healthy.", result.FinalAnalysis)
	assert.Nil(t, result.Error)

	// Verify Stage DB records: investigation + exec_summary
	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 2) // investigation + exec_summary
	assert.Equal(t, "investigation", stages[0].StageName)
	assert.Equal(t, 1, stages[0].StageIndex)
	assert.Equal(t, stage.StatusCompleted, stages[0].Status)
	assert.Equal(t, stage.StageTypeInvestigation, stages[0].StageType)
	assert.Equal(t, "Executive Summary", stages[1].StageName)
	assert.Equal(t, 2, stages[1].StageIndex)
	assert.Equal(t, stage.StageTypeExecSummary, stages[1].StageType)

	// Verify stage events: started + completed for investigation, + 2 for exec_summary
	require.Len(t, publisher.stageStatuses, 4)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[0].Status)
	assert.Equal(t, "investigation", publisher.stageStatuses[0].StageName)
	assert.Equal(t, "investigation", publisher.stageStatuses[0].StageType)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[1].Status)
	assert.Equal(t, "investigation", publisher.stageStatuses[1].StageType)
}

func TestExecutor_MultiStageChain(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "data-collection",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "diagnosis",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Two stages: each agent produces a final answer in 1 call
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			// Stage 1: data-collection
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Metrics show OOM on pod-1."},
			}},
			// Stage 2: diagnosis
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Root cause is memory leak in app container."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Root cause is memory leak in app container.", result.FinalAnalysis)
	assert.Nil(t, result.Error)

	// Verify Stage DB records: 2 investigation + exec_summary
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 3)

	// Verify AgentExecution records: 2 investigation + exec_summary
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 3)

	// Verify stage events: started + completed for each stage + 2 for exec_summary = 6 events
	require.Len(t, publisher.stageStatuses, 6)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[0].Status)
	assert.Equal(t, "data-collection", publisher.stageStatuses[0].StageName)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[1].Status)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[2].Status)
	assert.Equal(t, "diagnosis", publisher.stageStatuses[2].StageName)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[3].Status)

	// Verify session progress was updated (3 stages: 2 investigation + exec_summary)
	updatedSession, err := entClient.AlertSession.Get(context.Background(), session.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedSession.CurrentStageIndex)
	assert.Equal(t, 3, *updatedSession.CurrentStageIndex)
}

func TestExecutor_FailFast(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "stage-1",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "stage-2",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Stage 1 LLM returns an error on all calls
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{err: fmt.Errorf("LLM connection failed")},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	assert.NotNil(t, result.Error)
	assert.Nil(t, result.Labels, "skipped exec summary must leave labels nil")

	// Only 1 stage should have been created (stage-2 never starts)
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, stages, 1)
	assert.Equal(t, "stage-1", stages[0].StageName)

	// Verify stage events: started + failed for stage 1 only
	require.Len(t, publisher.stageStatuses, 2)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[0].Status)
	assert.Equal(t, events.StageStatusFailed, publisher.stageStatuses[1].Status)
}

func TestExecutor_CancellationBetweenStages(t *testing.T) {
	// Table-driven: both variants cancel between stages; they differ only in
	// the fallback mock error returned if stage-2's LLM call races past the
	// cancel check.
	tests := []struct {
		name          string
		stage2MockErr error
	}{
		{
			name:          "context canceled",
			stage2MockErr: context.Canceled,
		},
		{
			name:          "deadline exceeded",
			stage2MockErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entClient, _ := util.SetupTestDatabase(t)

			chain := &config.ChainConfig{
				AlertTypes: []string{"test-alert"},
				Stages: []config.StageConfig{
					{
						Name: "stage-1",
						Agents: []config.StageAgentConfig{
							{Name: "TestAgent"},
						},
					},
					{
						Name: "stage-2",
						Agents: []config.StageAgentConfig{
							{Name: "TestAgent"},
						},
					},
				},
			}

			llm := &mockLLMClient{
				responses: []mockLLMResponse{
					// Stage 1 agent final answer
					{chunks: []agent.Chunk{
						&agent.TextChunk{Content: "Stage 1 complete."},
					}},
					// Stage 2 fallback if the cancel isn't detected before the LLM call
					{err: tc.stage2MockErr},
				},
			}

			cfg := testConfig("test-chain", chain)
			publisher := &testEventPublisher{}
			executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
			session := createExecutorTestSession(t, entClient, "test-chain")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			resultCh := make(chan *ExecutionResult, 1)
			go func() {
				resultCh <- executor.Execute(ctx, session)
			}()

			// Wait for stage-1 to complete, then cancel before stage-2 starts.
			timeout := time.After(5 * time.Second)
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()

			stage1Done := false
			for !stage1Done {
				select {
				case <-tick.C:
					if publisher.hasStageStatus("stage-1", events.StageStatusCompleted) {
						cancel()
						stage1Done = true
					}
				case <-timeout:
					t.Fatal("timed out waiting for stage-1 to complete")
				}
			}

			result := <-resultCh

			require.NotNil(t, result)
			// The result should be cancelled or failed depending on the race
			// between cancel detection and stage-2 start.
			assert.Contains(t, []alertsession.Status{
				alertsession.StatusCancelled,
				alertsession.StatusFailed,
			}, result.Status)

			// Stage-2 should either not exist or have failed
			stages, err := entClient.Stage.Query().All(context.Background())
			require.NoError(t, err)
			assert.GreaterOrEqual(t, len(stages), 1)
		})
	}
}

func TestExecutor_ExecutiveSummaryGenerated(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// LLM call 1: investigation agent final answer
	// LLM call 2: executive summary (via ExecSummaryController / SingleShotController)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM killed pod-1 due to memory leak."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Executive summary: Pod-1 OOM killed.\nLABELS: noise"},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "OOM killed pod-1 due to memory leak.", result.FinalAnalysis)
	assert.Equal(t, "Executive summary: Pod-1 OOM killed.", result.ExecutiveSummary)
	assert.Empty(t, result.ExecutiveSummaryError)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"noise"}, *result.Labels)

	// Verify exec_summary Stage DB record was created.
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)

	var execSummaryStage *ent.Stage
	for _, stg := range stages {
		if stg.StageType == stage.StageTypeExecSummary {
			execSummaryStage = stg
			break
		}
	}
	require.NotNil(t, execSummaryStage, "should have exec_summary Stage record")
	assert.Equal(t, "Executive Summary", execSummaryStage.StageName)
	assert.Equal(t, session.ID, execSummaryStage.SessionID)

	// Verify executive_summary LLM interaction is stage-level (non-nil stage_id and execution_id).
	// Exec summary interactions are created by the agent framework, not session-level.
	llmInteractions, err := entClient.LLMInteraction.Query().All(context.Background())
	require.NoError(t, err)

	var execSummaryInteraction *ent.LLMInteraction
	for _, li := range llmInteractions {
		if li.InteractionType == llminteraction.InteractionTypeExecutiveSummary {
			execSummaryInteraction = li
			break
		}
	}
	require.NotNil(t, execSummaryInteraction, "should have executive_summary LLM interaction")
	assert.NotNil(t, execSummaryInteraction.StageID, "exec summary interaction should have a stage_id")
	assert.NotNil(t, execSummaryInteraction.ExecutionID, "exec summary interaction should have an execution_id")
	assert.Equal(t, session.ID, execSummaryInteraction.SessionID)
	assert.NotNil(t, execSummaryInteraction.DurationMs, "should record duration")

	// Verify stage.status events include exec_summary started and terminal events.
	publisher.mu.Lock()
	stageEvents := publisher.stageStatuses
	publisher.mu.Unlock()
	var execSummaryStarted, execSummaryTerminal bool
	for _, ev := range stageEvents {
		if ev.StageType == string(stage.StageTypeExecSummary) {
			if ev.Status == "started" {
				execSummaryStarted = true
			} else {
				execSummaryTerminal = true
			}
		}
	}
	assert.True(t, execSummaryStarted, "should publish exec_summary stage.status: started")
	assert.True(t, execSummaryTerminal, "should publish exec_summary stage.status terminal event")

	tlEvents, err := entClient.TimelineEvent.Query().All(t.Context())
	require.NoError(t, err)
	for _, ev := range tlEvents {
		if ev.EventType == timelineevent.EventTypeFinalAnalysis || ev.EventType == timelineevent.EventTypeLlmResponse {
			assert.NotContains(t, ev.Content, "LABELS:", "timeline %s should have LABELS trailer stripped", ev.EventType)
		}
	}
}

// Verify that the no-longer-created executive_summary timeline event is absent in new sessions.
// Legacy sessions may still have this event; new sessions use stage-based timeline events.
func TestExecutor_ExecutiveSummaryNoLegacyTimelineEvent(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{Name: "investigation", Agents: []config.StageAgentConfig{{Name: "TestAgent"}}},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "OOM killed pod-1."}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Summary: OOM."}}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)

	tlEvents, err := entClient.TimelineEvent.Query().All(context.Background())
	require.NoError(t, err)
	require.NotEmpty(t, tlEvents, "timeline events should have been created")

	for _, ev := range tlEvents {
		assert.NotEqual(t, timelineevent.EventTypeExecutiveSummary, ev.EventType,
			"new sessions should not create legacy executive_summary timeline events")
	}
}

func TestExecutor_ExecutiveSummaryFailOpen(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// LLM call 1: agent final answer
	// LLM call 2: executive summary fails
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM killed pod-1."},
			}},
			{err: fmt.Errorf("executive summary LLM timeout")},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	// Session still completes despite summary failure (fail-open)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "OOM killed pod-1.", result.FinalAnalysis)
	assert.Empty(t, result.ExecutiveSummary)
	assert.NotEmpty(t, result.ExecutiveSummaryError)
	assert.Nil(t, result.Labels)
}

func TestExecutor_SessionLabelsCustomMap(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		LabelMap:   "oncall",
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Workload is down; human must restart it."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Human must restart the workload.\nLABELS: page"},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	cfg.LabelMaps["oncall"] = config.LabelMap{
		Multi: false,
		Labels: []config.LabelSpec{
			{Label: "monitor", Description: "watch"},
			{Label: "page", Description: "intervene"},
			{Label: "false_positive", Description: "close"},
		},
	}

	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Human must restart the workload.", result.ExecutiveSummary)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"page"}, *result.Labels)
}

func TestExecutor_SessionLabelsNoTrailerIsEmptySlice(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM killed pod-1 due to memory leak."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Executive summary: Pod-1 OOM killed."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	require.NotNil(t, result.Labels)
	assert.Empty(t, *result.Labels)
}

func TestExecutor_ExecutiveSummaryTrailerOnlyDeletesTimeline(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM killed pod-1 due to memory leak."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "LABELS: noise"},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	assert.Equal(t, "", result.ExecutiveSummary)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"noise"}, *result.Labels)

	execs, err := entClient.AgentExecution.Query().All(t.Context())
	require.NoError(t, err)
	var execSummaryID string
	for _, ex := range execs {
		if ex.AgentName == config.AgentNameExecSummary {
			execSummaryID = ex.ID
			break
		}
	}
	require.NotEmpty(t, execSummaryID)

	remaining, err := entClient.TimelineEvent.Query().
		Where(
			timelineevent.ExecutionIDEQ(execSummaryID),
			timelineevent.EventTypeIn(timelineevent.EventTypeFinalAnalysis, timelineevent.EventTypeLlmResponse),
		).
		All(t.Context())
	require.NoError(t, err)
	assert.Empty(t, remaining, "trailer-only exec-summary timeline events should be deleted")
}

func TestExecutor_UnknownLabelMapFailOpen(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		LabelMap:   "does-not-exist",
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM killed pod-1."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Empty(t, result.ExecutiveSummary)
	assert.Contains(t, result.ExecutiveSummaryError, `unknown label map "does-not-exist"`)
	assert.Nil(t, result.Labels)
}

func sessionFieldsChain(fieldSet string) *config.ChainConfig {
	return &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		FieldSet:   fieldSet,
		Stages: []config.StageConfig{
			{
				Name:   "investigation",
				Agents: []config.StageAgentConfig{{Name: "TestAgent"}},
			},
		},
	}
}

func sessionFieldsCatalog() map[string]config.FieldSet {
	return map[string]config.FieldSet{
		"incident": {Fields: []config.FieldSpec{
			{Name: "hosts", Description: "Affected hosts."},
			{Name: "services", Description: "Causing services.", RequiredLabels: []string{"action"}},
		}},
	}
}

func TestExecutor_SessionFields(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "checkout overloaded node-17."}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "checkout overloaded node-17.\nLABELS: action"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: `{"hosts": ["node-17"], "services": ["checkout"]}`}}},
		},
	}

	cfg := testConfig("test-chain", sessionFieldsChain("incident"))
	cfg.FieldSets = sessionFieldsCatalog()
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "checkout overloaded node-17.", result.ExecutiveSummary)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"action"}, *result.Labels)
	assert.Equal(t, map[string][]string{"hosts": {"node-17"}, "services": {"checkout"}}, result.Fields)
	assert.Equal(t, 3, llm.callCount)

	// The extraction is recorded on the exec-summary stage.
	interactions, err := entClient.LLMInteraction.Query().
		Where(llminteraction.InteractionTypeEQ(llminteraction.InteractionTypeFieldExtraction)).
		WithStage().
		All(t.Context())
	require.NoError(t, err)
	require.Len(t, interactions, 1)
	require.NotNil(t, interactions[0].Edges.Stage)
	assert.Equal(t, stage.StageTypeExecSummary, interactions[0].Edges.Stage.StageType)
}

func TestExecutor_SessionFieldsDisabled(t *testing.T) {
	tests := []struct {
		name            string
		defaultFieldSet string
		chainFieldSet   string
	}{
		{name: "no field set selected"},
		{name: "chain opts out with none", defaultFieldSet: "incident", chainFieldSet: config.FieldSetNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entClient, _ := util.SetupTestDatabase(t)
			llm := &mockLLMClient{
				responses: []mockLLMResponse{
					{chunks: []agent.Chunk{&agent.TextChunk{Content: "checkout overloaded node-17."}}},
					{chunks: []agent.Chunk{&agent.TextChunk{Content: "Summary.\nLABELS: action"}}},
				},
			}
			cfg := testConfig("test-chain", sessionFieldsChain(tt.chainFieldSet))
			cfg.FieldSets = sessionFieldsCatalog()
			cfg.Defaults.FieldSet = tt.defaultFieldSet
			executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
			session := createExecutorTestSession(t, entClient, "test-chain")

			result := executor.Execute(t.Context(), session)
			require.NotNil(t, result)
			assert.Equal(t, alertsession.StatusCompleted, result.Status)
			assert.Nil(t, result.Fields)
			assert.Equal(t, 2, llm.callCount, "no extraction call")
		})
	}
}

func TestExecutor_SessionFieldsSurviveSummaryFailure(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "OOM killed pod on node-17."}}},
			{err: fmt.Errorf("executive summary LLM timeout")},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: `{"hosts": ["node-17"]}`}}},
		},
	}

	cfg := testConfig("test-chain", sessionFieldsChain(""))
	cfg.FieldSets = sessionFieldsCatalog()
	cfg.Defaults.FieldSet = "incident"
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Empty(t, result.ExecutiveSummary)
	assert.NotEmpty(t, result.ExecutiveSummaryError)
	assert.Nil(t, result.Labels)
	assert.Equal(t, map[string][]string{"hosts": {"node-17"}}, result.Fields,
		"only the unconditional field applies when labels are unknown")
}

func TestExecutor_MultiAgentAllSucceed(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "parallel-investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Two agents, each gets one LLM call (max_iterations=1, final answer on first call)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Agent 1 found OOM."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Agent 2 found memory leak."},
			}},
			// Synthesis agent
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized: Both agents agree on memory issue."},
			}},
			// Exec summary agent
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "OOM caused by memory leak in application."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	// Final analysis comes from synthesis
	assert.Contains(t, result.FinalAnalysis, "Synthesized")

	// Verify DB: 3 stages (investigation + synthesis + exec_summary)
	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 3)

	// Investigation stage
	assert.Equal(t, "parallel-investigation", stages[0].StageName)
	assert.Equal(t, stage.StageTypeInvestigation, stages[0].StageType)
	assert.Equal(t, 2, stages[0].ExpectedAgentCount)
	assert.NotNil(t, stages[0].ParallelType)
	assert.Equal(t, stage.ParallelTypeMultiAgent, *stages[0].ParallelType)
	assert.Equal(t, stage.StatusCompleted, stages[0].Status)

	// Synthesis stage
	assert.Equal(t, "parallel-investigation - Synthesis", stages[1].StageName)
	assert.Equal(t, stage.StageTypeSynthesis, stages[1].StageType)
	assert.Equal(t, 1, stages[1].ExpectedAgentCount)
	assert.Nil(t, stages[1].ParallelType)
	assert.Equal(t, stage.StatusCompleted, stages[1].Status)

	// Verify AgentExecution records: 2 investigation + 1 synthesis + 1 exec_summary
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, execs, 4)

	// Verify stage events: started+completed for investigation, started+completed for synthesis
	// + 2 for exec_summary = 6 total
	require.Len(t, publisher.stageStatuses, 6)
	assert.Equal(t, "parallel-investigation", publisher.stageStatuses[0].StageName)
	assert.Equal(t, "investigation", publisher.stageStatuses[0].StageType)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[0].Status)
	assert.Equal(t, "investigation", publisher.stageStatuses[1].StageType)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[1].Status)
	assert.Equal(t, "parallel-investigation - Synthesis", publisher.stageStatuses[2].StageName)
	assert.Equal(t, "synthesis", publisher.stageStatuses[2].StageType)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[2].Status)
	assert.Equal(t, "synthesis", publisher.stageStatuses[3].StageType)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[3].Status)

	// Verify execution.status events: each agent emits active + terminal.
	// 4 agents (2 investigation + 1 synthesis + 1 exec_summary) × 2 events = 8 total.
	execStatuses := publisher.getExecutionStatuses()
	require.Len(t, execStatuses, 8, "expected 8 execution.status events (active+completed for each of 4 agents)")
	for _, es := range execStatuses {
		assert.NotEmpty(t, es.ExecutionID, "execution.status should include execution_id")
		assert.Equal(t, events.EventTypeExecutionStatus, es.Type, "event type should be execution.status")
	}

	// 4 "active" events (one per agent at startup, including exec_summary)
	activeEvents := publisher.filterExecutionStatuses("active")
	assert.Len(t, activeEvents, 4, "each agent should emit execution.status: active at startup")

	// All 4 agents should complete: 2 investigation + 1 synthesis + 1 exec_summary
	completedEvents := publisher.filterExecutionStatuses("completed")
	assert.Len(t, completedEvents, 4, "all agents (2 investigation + synthesis + exec_summary) should complete")

	// Verify AgentIndex preserves chain config ordering (1-based).
	// Investigation stage has 2 agents → AgentIndex 1 and 2.
	// Synthesis stage has 1 agent → AgentIndex 1.
	// Collect indices from "active" events (one per agent, covers all code paths).
	activeIndices := make([]int, len(activeEvents))
	for i, ae := range activeEvents {
		activeIndices[i] = ae.AgentIndex
	}
	assert.Contains(t, activeIndices, 1, "should have agent_index=1")
	assert.Contains(t, activeIndices, 2, "should have agent_index=2 for second parallel agent")
	// All events should have non-zero AgentIndex.
	for _, es := range execStatuses {
		assert.Greater(t, es.AgentIndex, 0, "execution.status events must have positive agent_index")
	}
}

func TestExecutor_MultiAgentOneFailsPolicyAll(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:          "investigation",
				SuccessPolicy: config.SuccessPolicyAll,
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Agent 1 succeeds, Agent 2 fails (no mock response → error)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Agent 1 OK."},
			}},
			{err: fmt.Errorf("LLM timeout")},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	// policy=all: one failure means stage fails
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Error(), "multi-agent stage failed")

	// Both agents should have execution records (all agents run to completion)
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, execs, 2)

	// Verify execution.status events: both agents emit active + terminal.
	// 2 agents × 2 events each = 4 total.
	execStatuses := publisher.getExecutionStatuses()
	require.Len(t, execStatuses, 4, "expected 4 execution.status events (active+terminal for each of 2 agents)")

	for _, es := range execStatuses {
		assert.NotEmpty(t, es.ExecutionID)
		assert.Equal(t, events.EventTypeExecutionStatus, es.Type)
	}

	// 2 "active" events (one per agent at startup)
	activeEvents := publisher.filterExecutionStatuses("active")
	assert.Len(t, activeEvents, 2, "each agent should emit execution.status: active at startup")

	// Terminal events: one completed, one failed
	completedEvents := publisher.filterExecutionStatuses("completed")
	failedEvents := publisher.filterExecutionStatuses("failed")
	assert.Len(t, completedEvents, 1, "one agent should have completed")
	assert.Len(t, failedEvents, 1, "one agent should have failed")

	// Verify AgentIndex: parallel agents should have distinct indices 1 and 2.
	activeIndices := []int{activeEvents[0].AgentIndex, activeEvents[1].AgentIndex}
	assert.ElementsMatch(t, []int{1, 2}, activeIndices, "parallel agents should have agent_index 1 and 2")
}

func TestExecutor_MultiAgentOneFailsPolicyAny(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:          "investigation",
				SuccessPolicy: config.SuccessPolicyAny,
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Agent 1 succeeds, Agent 2 fails
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Agent 1 found the issue."},
			}},
			{err: fmt.Errorf("LLM timeout")},
			// Agent 2 forced conclusion (attempted after max iterations)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Agent 2 could not complete due to errors."},
			}},
			// Synthesis agent (runs because stage succeeded with >1 agent)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized from 1 successful agent."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	// policy=any: one success means stage succeeds
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Nil(t, result.Error)

	// Both agents ran + synthesis + exec_summary = 4 executions
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, execs, 4)
}

func TestExecutor_NilEventPublisher(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "All good."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	// nil eventPublisher — should not panic
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
}

func TestExecutor_ReplicaAllSucceed(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:     "replicated-stage",
				Replicas: 3,
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// 3 replicas + 1 synthesis = 4 LLM calls
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Replica 1 result."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Replica 2 result."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Replica 3 result."},
			}},
			// Synthesis
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized from 3 replicas."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Contains(t, result.FinalAnalysis, "Synthesized from 3 replicas")

	// Verify DB: investigation stage + synthesis stage + exec_summary
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 3)

	// Investigation stage: replicas=3 → parallel_type=replica
	assert.Equal(t, "replicated-stage", stages[0].StageName)
	assert.Equal(t, 3, stages[0].ExpectedAgentCount)
	assert.NotNil(t, stages[0].ParallelType)
	assert.Equal(t, stage.ParallelTypeReplica, *stages[0].ParallelType)

	// Verify replica naming: TestAgent-1, TestAgent-2, TestAgent-3
	execs, err := entClient.AgentExecution.Query().
		Where(agentexecution.StageIDEQ(stages[0].ID)).
		All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 3)

	// Collect names (order may vary due to goroutine scheduling)
	names := make(map[string]bool)
	for _, e := range execs {
		names[e.AgentName] = true
	}
	assert.True(t, names["TestAgent-1"], "should have TestAgent-1")
	assert.True(t, names["TestAgent-2"], "should have TestAgent-2")
	assert.True(t, names["TestAgent-3"], "should have TestAgent-3")
}

func TestExecutor_EmptyChainStages(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages:     []config.StageConfig{}, // No stages
	}

	llm := &mockLLMClient{}
	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Error(), "no stages")
}

func TestExecutor_ContextPassedBetweenStages(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "data-collection",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "diagnosis",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Use capturing mock to inspect what messages reach the LLM
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			// Stage 1
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Pod-1 has OOM errors."},
			}},
			// Stage 2
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Memory leak in app."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)

	// The LLM should have been called at least 2 times (one per stage)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 2)

	// Stage 2's LLM call should contain chain context from stage 1 in its messages.
	// The prompt builder wraps stage context into the system/user message.
	stage2Input := llm.capturedInputs[1]
	var foundContext bool
	for _, msg := range stage2Input.Messages {
		if containsChainContextMarkers(msg.Content, "data-collection") {
			foundContext = true
			// Verify stage 1's analysis is embedded in the context
			assert.Contains(t, msg.Content, "Pod-1 has OOM errors.")
			break
		}
	}
	assert.True(t, foundContext, "stage 2 LLM call should contain chain context from stage 1")
}

// containsChainContextMarkers checks if text contains the formal chain context
// delimiter or any of the given stage names (indicating chain context is present).
func containsChainContextMarkers(text string, stageNames ...string) bool {
	if strings.Contains(text, "CHAIN_CONTEXT_START") {
		return true
	}
	for _, name := range stageNames {
		if strings.Contains(text, name) {
			return true
		}
	}
	return false
}

func TestExecutor_StageEventsHaveCorrectIndex(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "stage-a",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "stage-b",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Done A."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Done B."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)

	// 4 stage events for investigation stages + 2 for exec_summary = 6
	require.Len(t, publisher.stageStatuses, 6)

	// Stage A events should have index 1 (1-based for clients)
	assert.Equal(t, 1, publisher.stageStatuses[0].StageIndex)
	assert.Equal(t, "stage-a", publisher.stageStatuses[0].StageName)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[0].Status)

	assert.Equal(t, 1, publisher.stageStatuses[1].StageIndex)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[1].Status)

	// Stage B events should have index 2
	assert.Equal(t, 2, publisher.stageStatuses[2].StageIndex)
	assert.Equal(t, "stage-b", publisher.stageStatuses[2].StageName)
	assert.Equal(t, events.StageStatusStarted, publisher.stageStatuses[2].Status)

	assert.Equal(t, 2, publisher.stageStatuses[3].StageIndex)
	assert.Equal(t, events.StageStatusCompleted, publisher.stageStatuses[3].Status)

	// All events should have a non-empty StageID (started events now published inside executeStage)
	for i, s := range publisher.stageStatuses {
		assert.NotEmpty(t, s.StageID, "event %d (%s) should have stageID", i, s.Status)
	}
}

// ────────────────────────────────────────────────────────────
// Parallel execution tests
// ────────────────────────────────────────────────────────────

func TestExecutor_SynthesisSkippedForSingleAgent(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Single agent analysis."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Single agent analysis.", result.FinalAnalysis)

	// 2 stages: investigation + exec_summary (synthesis is skipped for single-agent stages)
	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	assert.Len(t, stages, 2)
	assert.Equal(t, "investigation", stages[0].StageName)

	// 2 executions: investigation agent + exec_summary agent
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, execs, 2)
}

func TestExecutor_SynthesisFailure(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
		},
	}

	// 2 agents succeed, synthesis fails
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Result A."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Result B."},
			}},
			// Synthesis LLM call fails
			{err: fmt.Errorf("synthesis LLM timeout")},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	// Synthesis failure causes chain to fail
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	assert.NotNil(t, result.Error)

	// 2 stages: investigation (completed) + synthesis (failed)
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)
	assert.Len(t, stages, 2)
	assert.Equal(t, stage.StatusCompleted, stages[0].Status)

	// Verify both investigation stage events AND synthesis stage events were published
	assert.True(t, publisher.hasStageStatus("investigation", events.StageStatusStarted))
	assert.True(t, publisher.hasStageStatus("investigation", events.StageStatusCompleted))
	assert.True(t, publisher.hasStageStatus("investigation - Synthesis", events.StageStatusStarted))
	assert.True(t, publisher.hasStageStatus("investigation - Synthesis", events.StageStatusFailed))
}

func TestExecutor_SynthesisWithDefaults(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	// No synthesis: config block — defaults should apply (SynthesisAgent, synthesis strategy)
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
				// No Synthesis field
			},
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Result A."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Result B."},
			}},
			// Synthesis (SynthesisAgent uses synthesis strategy — single call, no tools)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Default synthesis result."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Contains(t, result.FinalAnalysis, "Default synthesis result")

	// Verify synthesis agent execution used default name
	// 4 execs: 2 investigation agents + SynthesisAgent + ExecSummaryAgent
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 4)

	// Find synthesis execution
	var synthExec *ent.AgentExecution
	for _, e := range execs {
		if e.AgentName == config.AgentNameSynthesis {
			synthExec = e
			break
		}
	}
	require.NotNil(t, synthExec, "should have SynthesisAgent execution")
	assert.Equal(t, string(config.LLMBackendLangChain), synthExec.LlmBackend)
}

func TestExecutor_AgentExecutionStoresResolvedBackend(t *testing.T) {
	// When the LLM backend is set in the agent registry (not at
	// stage level), the AgentExecution DB record must store the resolved
	// backend — not the empty stage-level value or the system default.
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 1
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "NativeAgent"},    // no backend override at stage level
					{Name: "LangChainAgent"}, // no backend override at stage level
				},
			},
		},
	}

	// LLM: agent1 answer, agent2 answer, synthesis, exec_summary
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Native result."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "LangChain result."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesis done."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Executive summary."},
			}},
		},
	}

	// Agent registry defines backends; stage config does NOT override them.
	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain, // system default
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"NativeAgent": {
				LLMBackend:    config.LLMBackendNativeGemini,
				MaxIterations: &maxIter,
			},
			"LangChainAgent": {
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameSynthesis: {
				Type:          config.AgentTypeSynthesis,
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type:       config.AgentTypeExecSummary,
				LLMBackend: config.LLMBackendLangChain,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		}),
		ChainRegistry:     config.NewChainRegistry(map[string]*config.ChainConfig{"test-chain": chain}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)

	// Verify execution records store the resolved backend from agent registry
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 4) // NativeAgent, LangChainAgent, SynthesisAgent, ExecSummaryAgent

	execByName := make(map[string]*ent.AgentExecution)
	for _, e := range execs {
		execByName[e.AgentName] = e
	}

	require.Contains(t, execByName, "NativeAgent")
	assert.Equal(t, string(config.LLMBackendNativeGemini), execByName["NativeAgent"].LlmBackend,
		"NativeAgent should have resolved backend from agent registry, not default")
	require.NotNil(t, execByName["NativeAgent"].ModelName)
	assert.Equal(t, "test-model", *execByName["NativeAgent"].ModelName)

	require.Contains(t, execByName, "LangChainAgent")
	assert.Equal(t, string(config.LLMBackendLangChain), execByName["LangChainAgent"].LlmBackend,
		"LangChainAgent should have resolved backend from agent registry")
	require.NotNil(t, execByName["LangChainAgent"].ModelName)
	assert.Equal(t, "test-model", *execByName["LangChainAgent"].ModelName)

	require.Contains(t, execByName, config.AgentNameSynthesis)
	assert.Equal(t, string(config.LLMBackendLangChain), execByName[config.AgentNameSynthesis].LlmBackend)
	require.NotNil(t, execByName[config.AgentNameSynthesis].ModelName)
	assert.Equal(t, "test-model", *execByName[config.AgentNameSynthesis].ModelName)

	// Verify the synthesis LLM call received correct backend labels.
	// The 3rd LLM call is synthesis — its input messages should contain
	// the correct agent backend labels.
	require.GreaterOrEqual(t, len(llm.capturedInputs), 3)
	synthInput := llm.capturedInputs[2]
	synthUserMsg := ""
	for _, msg := range synthInput.Messages {
		if msg.Role == agent.RoleUser {
			synthUserMsg = msg.Content
		}
	}
	assert.Contains(t, synthUserMsg, "NativeAgent (google-native, test-model)",
		"synthesis prompt should show resolved backend and model for NativeAgent")
	assert.Contains(t, synthUserMsg, "LangChainAgent (langchain, test-model)",
		"synthesis prompt should show resolved backend and model for LangChainAgent")
}

func TestExecutor_MultiAgentThenSingleAgent(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "parallel-investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
			{
				Name: "final-diagnosis",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			// Agent 1
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Finding A."},
			}},
			// Agent 2
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Finding B."},
			}},
			// Synthesis
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized findings from parallel investigation."},
			}},
			// Final single-agent stage
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Final diagnosis."},
			}},
			// Exec summary
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Executive summary."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Final diagnosis.", result.FinalAnalysis)

	// 4 stages: investigation, synthesis, final-diagnosis, exec_summary
	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	assert.Len(t, stages, 4)
	assert.Equal(t, "parallel-investigation", stages[0].StageName)
	assert.Equal(t, "parallel-investigation - Synthesis", stages[1].StageName)
	assert.Equal(t, "final-diagnosis", stages[2].StageName)

	// The final-diagnosis stage's LLM input should contain synthesis context.
	// Search all captured inputs (order may vary due to concurrency + executive summary).
	require.GreaterOrEqual(t, len(llm.capturedInputs), 4)
	var foundSynthesisContext bool
	for _, input := range llm.capturedInputs {
		for _, msg := range input.Messages {
			if strings.Contains(msg.Content, "Synthesized findings") || strings.Contains(msg.Content, "CHAIN_CONTEXT_START") {
				foundSynthesisContext = true
				break
			}
		}
		if foundSynthesisContext {
			break
		}
	}
	assert.True(t, foundSynthesisContext, "final stage should receive synthesis context")

	// Verify dbStageIndex tracking: investigation=1, synthesis=2, final-diagnosis=3, exec_summary=4
	assert.Equal(t, 1, stages[0].StageIndex)
	assert.Equal(t, 2, stages[1].StageIndex)
	assert.Equal(t, 3, stages[2].StageIndex)

	// 8 stage events: started+completed for each of 3 stages + 2 for exec_summary
	require.Len(t, publisher.stageStatuses, 8)
}

func TestExecutor_StatusAggregationEdgeCases(t *testing.T) {
	// Unit test for aggregateStatus — no DB needed
	tests := []struct {
		name     string
		results  []agentResult
		policy   config.SuccessPolicy
		expected alertsession.Status
	}{
		{
			name: "all completed, policy=all",
			results: []agentResult{
				{status: agent.ExecutionStatusCompleted},
				{status: agent.ExecutionStatusCompleted},
			},
			policy:   config.SuccessPolicyAll,
			expected: alertsession.StatusCompleted,
		},
		{
			name: "all completed, policy=any",
			results: []agentResult{
				{status: agent.ExecutionStatusCompleted},
				{status: agent.ExecutionStatusCompleted},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusCompleted,
		},
		{
			name: "one failed, policy=all → failed",
			results: []agentResult{
				{status: agent.ExecutionStatusCompleted},
				{status: agent.ExecutionStatusFailed},
			},
			policy:   config.SuccessPolicyAll,
			expected: alertsession.StatusFailed,
		},
		{
			name: "one failed, policy=any → completed",
			results: []agentResult{
				{status: agent.ExecutionStatusCompleted},
				{status: agent.ExecutionStatusFailed},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusCompleted,
		},
		{
			name: "all timed out → timed_out",
			results: []agentResult{
				{status: agent.ExecutionStatusTimedOut},
				{status: agent.ExecutionStatusTimedOut},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusTimedOut,
		},
		{
			name: "all cancelled → cancelled",
			results: []agentResult{
				{status: agent.ExecutionStatusCancelled},
				{status: agent.ExecutionStatusCancelled},
			},
			policy:   config.SuccessPolicyAll,
			expected: alertsession.StatusCancelled,
		},
		{
			name: "mixed failures → failed",
			results: []agentResult{
				{status: agent.ExecutionStatusTimedOut},
				{status: agent.ExecutionStatusFailed},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusFailed,
		},
		{
			name: "single agent completed",
			results: []agentResult{
				{status: agent.ExecutionStatusCompleted},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusCompleted,
		},
		{
			name: "single agent failed",
			results: []agentResult{
				{status: agent.ExecutionStatusFailed},
			},
			policy:   config.SuccessPolicyAny,
			expected: alertsession.StatusFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := aggregateStatus(tc.results, tc.policy)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestExecutor_SuccessPolicyDefaulting(t *testing.T) {
	// Unit test for resolvedSuccessPolicy
	maxIter := 1

	tests := []struct {
		name           string
		stagePolicy    config.SuccessPolicy
		defaultPolicy  config.SuccessPolicy
		expectedPolicy config.SuccessPolicy
	}{
		{
			name:           "stage policy set",
			stagePolicy:    config.SuccessPolicyAll,
			defaultPolicy:  config.SuccessPolicyAny,
			expectedPolicy: config.SuccessPolicyAll,
		},
		{
			name:           "fall through to default",
			stagePolicy:    "",
			defaultPolicy:  config.SuccessPolicyAll,
			expectedPolicy: config.SuccessPolicyAll,
		},
		{
			name:           "fall through to fallback",
			stagePolicy:    "",
			defaultPolicy:  "",
			expectedPolicy: config.SuccessPolicyAny,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &RealSessionExecutor{
				cfg: &config.Config{
					Defaults: &config.Defaults{
						SuccessPolicy: tc.defaultPolicy,
						MaxIterations: &maxIter,
						LLMProvider:   "test",
						LLMBackend:    config.LLMBackendLangChain,
					},
				},
			}
			input := executeStageInput{
				stageConfig: config.StageConfig{
					SuccessPolicy: tc.stagePolicy,
				},
			}
			result := executor.resolvedSuccessPolicy(input)
			assert.Equal(t, tc.expectedPolicy, result)
		})
	}
}

func TestExecutor_ReplicaMixedResultsPolicyAny(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:          "replicated-stage",
				Replicas:      2,
				SuccessPolicy: config.SuccessPolicyAny,
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Replica 1 succeeds, Replica 2 fails
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Replica 1 OK."},
			}},
			{err: fmt.Errorf("Replica 2 LLM error")},
			// Replica 2 forced conclusion (attempted after max iterations)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Replica 2 could not complete due to errors."},
			}},
			// Synthesis (stage completed because policy=any)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized from 1 successful replica."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	// policy=any → stage succeeds if at least one replica completed
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Contains(t, result.FinalAnalysis, "Synthesized from 1 successful replica")
}

func TestExecutor_ContextIsolation(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "parallel-stage",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
					{Name: "TestAgent"},
				},
			},
		},
	}

	// Both agents succeed
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "A done."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "B done."},
			}},
			// Synthesis
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Synthesized."},
			}},
		},
	}

	cfg := testConfig("test-chain", chain)
	executor := NewRealSessionExecutor(cfg, entClient, llm, nil, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)

	// Verify each agent's timeline events are scoped to their own execution_id
	execs, err := entClient.AgentExecution.Query().
		Where(agentexecution.SessionIDEQ(session.ID)).
		All(context.Background())
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(execs), 2)

	for _, exec := range execs {
		// Each execution should have its own timeline events
		events, err := entClient.TimelineEvent.Query().
			Where(timelineevent.ExecutionIDEQ(exec.ID)).
			All(context.Background())
		require.NoError(t, err)
		// Each agent should have at least a final_analysis event
		assert.GreaterOrEqual(t, len(events), 1,
			"execution %s (%s) should have timeline events", exec.ID, exec.AgentName)

		// All events should reference this execution
		for _, ev := range events {
			require.NotNil(t, ev.ExecutionID)
			assert.Equal(t, exec.ID, *ev.ExecutionID)
		}
	}
}

func TestExecutor_BuildConfigs(t *testing.T) {
	// Unit test for buildConfigs, buildMultiAgentConfigs, buildReplicaConfigs

	t.Run("single agent", func(t *testing.T) {
		stageCfg := config.StageConfig{
			Agents: []config.StageAgentConfig{
				{Name: "AgentA"},
			},
		}
		configs := buildConfigs(stageCfg)
		require.Len(t, configs, 1)
		assert.Equal(t, "AgentA", configs[0].agentConfig.Name)
		assert.Equal(t, "AgentA", configs[0].displayName)
	})

	t.Run("multi-agent", func(t *testing.T) {
		stageCfg := config.StageConfig{
			Agents: []config.StageAgentConfig{
				{Name: "AgentA"},
				{Name: "AgentB"},
			},
		}
		configs := buildConfigs(stageCfg)
		require.Len(t, configs, 2)
		assert.Equal(t, "AgentA", configs[0].displayName)
		assert.Equal(t, "AgentB", configs[1].displayName)
	})

	t.Run("replicas", func(t *testing.T) {
		stageCfg := config.StageConfig{
			Replicas: 3,
			Agents: []config.StageAgentConfig{
				{Name: config.AgentNameKubernetes},
			},
		}
		configs := buildConfigs(stageCfg)
		require.Len(t, configs, 3)
		assert.Equal(t, "KubernetesAgent-1", configs[0].displayName)
		assert.Equal(t, "KubernetesAgent-2", configs[1].displayName)
		assert.Equal(t, "KubernetesAgent-3", configs[2].displayName)
		// All replicas share the same base config name
		for _, c := range configs {
			assert.Equal(t, config.AgentNameKubernetes, c.agentConfig.Name)
		}
	})
}

func TestAggregateError(t *testing.T) {
	stageCfg := config.StageConfig{
		SuccessPolicy: config.SuccessPolicyAll,
	}

	t.Run("returns nil for completed stage", func(t *testing.T) {
		results := []agentResult{
			{status: agent.ExecutionStatusCompleted},
		}
		err := aggregateError(results, alertsession.StatusCompleted, stageCfg)
		assert.Nil(t, err)
	})

	t.Run("single agent passthrough", func(t *testing.T) {
		origErr := fmt.Errorf("LLM timeout")
		results := []agentResult{
			{status: agent.ExecutionStatusFailed, err: origErr},
		}
		err := aggregateError(results, alertsession.StatusFailed, stageCfg)
		assert.Equal(t, origErr, err)
	})

	t.Run("multi-agent lists each failed agent", func(t *testing.T) {
		results := []agentResult{
			{status: agent.ExecutionStatusCompleted},
			{status: agent.ExecutionStatusFailed, err: fmt.Errorf("timeout")},
			{status: agent.ExecutionStatusTimedOut, err: fmt.Errorf("deadline exceeded")},
		}
		err := aggregateError(results, alertsession.StatusFailed, stageCfg)
		require.NotNil(t, err)

		msg := err.Error()
		assert.Contains(t, msg, "2/3 executions failed (policy: all)")
		assert.Contains(t, msg, "agent 2 (failed): timeout")
		assert.Contains(t, msg, "agent 3 (timed_out): deadline exceeded")
		// Successful agent should NOT appear in the error
		assert.NotContains(t, msg, "agent 1")
	})

	t.Run("agent with nil error shows unknown error", func(t *testing.T) {
		results := []agentResult{
			{status: agent.ExecutionStatusCompleted},
			{status: agent.ExecutionStatusFailed, err: nil},
		}
		err := aggregateError(results, alertsession.StatusFailed, stageCfg)
		require.NotNil(t, err)
		assert.Contains(t, err.Error(), "unknown error")
	})

	t.Run("uses default policy label when stage policy empty", func(t *testing.T) {
		results := []agentResult{
			{status: agent.ExecutionStatusFailed},
			{status: agent.ExecutionStatusFailed},
		}
		emptyCfg := config.StageConfig{} // no SuccessPolicy
		err := aggregateError(results, alertsession.StatusFailed, emptyCfg)
		require.NotNil(t, err)
		assert.Contains(t, err.Error(), "policy: any")
	})
}

func TestParallelTypePtr(t *testing.T) {
	tests := []struct {
		name     string
		cfg      config.StageConfig
		expected *string
	}{
		{
			name:     "single agent",
			cfg:      config.StageConfig{Agents: []config.StageAgentConfig{{Name: "A"}}},
			expected: nil,
		},
		{
			name:     "multi-agent",
			cfg:      config.StageConfig{Agents: []config.StageAgentConfig{{Name: "A"}, {Name: "B"}}},
			expected: func() *string { s := "multi_agent"; return &s }(),
		},
		{
			name:     "replicas",
			cfg:      config.StageConfig{Replicas: 3, Agents: []config.StageAgentConfig{{Name: "A"}}},
			expected: func() *string { s := "replica"; return &s }(),
		},
		{
			name:     "replicas=1 treated as single",
			cfg:      config.StageConfig{Replicas: 1, Agents: []config.StageAgentConfig{{Name: "A"}}},
			expected: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := parallelTypePtr(tc.cfg)
			if tc.expected == nil {
				assert.Nil(t, result)
			} else {
				require.NotNil(t, result)
				assert.Equal(t, *tc.expected, *result)
			}
		})
	}
}

func TestSuccessPolicyPtr(t *testing.T) {
	t.Run("nil for single agent", func(t *testing.T) {
		cfg := config.StageConfig{Agents: []config.StageAgentConfig{{Name: "A"}}}
		result := successPolicyPtr(cfg, config.SuccessPolicyAny)
		assert.Nil(t, result)
	})

	t.Run("returns resolved policy for multi-agent", func(t *testing.T) {
		cfg := config.StageConfig{Agents: []config.StageAgentConfig{{Name: "A"}, {Name: "B"}}}
		result := successPolicyPtr(cfg, config.SuccessPolicyAll)
		require.NotNil(t, result)
		assert.Equal(t, "all", *result)
	})

	t.Run("returns resolved policy for replicas", func(t *testing.T) {
		cfg := config.StageConfig{Replicas: 2, Agents: []config.StageAgentConfig{{Name: "A"}}}
		result := successPolicyPtr(cfg, config.SuccessPolicyAny)
		require.NotNil(t, result)
		assert.Equal(t, "any", *result)
	})
}

func TestMapTerminalStatus(t *testing.T) {
	tests := []struct {
		status   alertsession.Status
		expected string
	}{
		{alertsession.StatusCompleted, events.StageStatusCompleted},
		{alertsession.StatusFailed, events.StageStatusFailed},
		{alertsession.StatusTimedOut, events.StageStatusTimedOut},
		{alertsession.StatusCancelled, events.StageStatusCancelled},
		{alertsession.StatusInProgress, events.StageStatusFailed}, // unexpected → failed
	}

	for _, tc := range tests {
		t.Run(string(tc.status), func(t *testing.T) {
			result := mapTerminalStatus(stageResult{status: tc.status})
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestCountExpectedStages(t *testing.T) {
	t.Run("single-agent stages only", func(t *testing.T) {
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "A"}}},
				{Agents: []config.StageAgentConfig{{Name: "B"}}},
			},
		}
		// 2 config stages + 0 synthesis + 1 executive summary = 3
		assert.Equal(t, 3, countExpectedStages(nil, chain))
	})

	t.Run("multi-agent stage adds synthesis", func(t *testing.T) {
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "A"}, {Name: "B"}}},
				{Agents: []config.StageAgentConfig{{Name: "C"}}},
			},
		}
		// 2 config stages + 1 synthesis (for first stage) + 1 executive summary = 4
		assert.Equal(t, 4, countExpectedStages(nil, chain))
	})

	t.Run("replica stage adds synthesis", func(t *testing.T) {
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Replicas: 3, Agents: []config.StageAgentConfig{{Name: "A"}}},
			},
		}
		// 1 config stage + 1 synthesis (replicas > 1) + 1 executive summary = 3
		assert.Equal(t, 3, countExpectedStages(nil, chain))
	})

	t.Run("all stages multi-agent", func(t *testing.T) {
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "A"}, {Name: "B"}}},
				{Agents: []config.StageAgentConfig{{Name: "C"}, {Name: "D"}}},
			},
		}
		// 2 config stages + 2 synthesis + 1 executive summary = 5
		assert.Equal(t, 5, countExpectedStages(nil, chain))
	})

	t.Run("empty chain", func(t *testing.T) {
		chain := &config.ChainConfig{}
		// 0 config stages + 0 synthesis + 1 executive summary = 1
		assert.Equal(t, 1, countExpectedStages(nil, chain))
	})

	t.Run("investigation then action adds compose", func(t *testing.T) {
		cfg := &config.Config{
			AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
				"Investigator": {Type: config.AgentTypeDefault},
				"Remediator":   {Type: config.AgentTypeAction},
			}),
		}
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "Investigator"}}},
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
			},
		}
		// 2 config + 0 synthesis + 1 compose + 1 executive summary = 4
		assert.Equal(t, 4, countExpectedStages(cfg, chain))
	})

	t.Run("action-only chain does not add compose", func(t *testing.T) {
		cfg := &config.Config{
			AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
				"Remediator": {Type: config.AgentTypeAction},
			}),
		}
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
			},
		}
		// 1 config + 0 synthesis + 0 compose + 1 executive summary = 2
		assert.Equal(t, 2, countExpectedStages(cfg, chain))
	})

	t.Run("investigation-only chain does not add compose", func(t *testing.T) {
		cfg := &config.Config{
			AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
				"Investigator": {Type: config.AgentTypeDefault},
			}),
		}
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "Investigator"}}},
			},
		}
		// 1 config + 0 synthesis + 0 compose + 1 executive summary = 2
		assert.Equal(t, 2, countExpectedStages(cfg, chain))
	})

	t.Run("investigation then consecutive actions adds compose per action", func(t *testing.T) {
		cfg := &config.Config{
			AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
				"Investigator": {Type: config.AgentTypeDefault},
				"Remediator":   {Type: config.AgentTypeAction},
			}),
		}
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "Investigator"}}},
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
			},
		}
		// 3 config + 0 synthesis + 2 compose + 1 executive summary = 6
		assert.Equal(t, 6, countExpectedStages(cfg, chain))
	})

	t.Run("consecutive action-only stages do not add compose", func(t *testing.T) {
		cfg := &config.Config{
			AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
				"Remediator": {Type: config.AgentTypeAction},
			}),
		}
		chain := &config.ChainConfig{
			Stages: []config.StageConfig{
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
				{Agents: []config.StageAgentConfig{{Name: "Remediator"}}},
			},
		}
		// 2 config + 0 synthesis + 0 compose + 1 executive summary = 3
		assert.Equal(t, 3, countExpectedStages(cfg, chain))
	})
}

// ────────────────────────────────────────────────────────────
// Post-activation failure tests
// ────────────────────────────────────────────────────────────

func TestExecutor_MCPSelectionFailureEmitsTerminalStatus(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:   "investigation",
				Agents: []config.StageAgentConfig{{Name: "TestAgent"}},
			},
		},
	}

	// LLM should never be called — execution fails before reaching the agent loop.
	llm := &mockLLMClient{}

	cfg := testConfig("test-chain", chain)
	// Registry is non-nil but empty, so any server reference in the override
	// will fail the Has() check inside resolveMCPSelection.
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)

	// Create session with an MCP override referencing a non-existent server.
	sessionID := uuid.New().String()
	session, err := entClient.AlertSession.Create().
		SetID(sessionID).
		SetAlertData("Test alert data").
		SetAgentType("test").
		SetAlertType("test-alert").
		SetChainID("test-chain").
		SetStatus(alertsession.StatusInProgress).
		SetAuthor("test").
		SetMcpSelection(map[string]interface{}{
			"servers": []interface{}{
				map[string]interface{}{"name": "nonexistent-server"},
			},
		}).
		Save(context.Background())
	require.NoError(t, err)

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Error(), "nonexistent-server")

	// Verify DB: execution record exists and is failed.
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, agentexecution.StatusFailed, execs[0].Status)

	// Verify execution.status events: active → failed.
	execStatuses := publisher.getExecutionStatuses()
	require.Len(t, execStatuses, 2, "expected 2 execution.status events (active + failed)")

	activeEvents := publisher.filterExecutionStatuses("active")
	assert.Len(t, activeEvents, 1, "agent should emit execution.status: active at startup")

	failedEvents := publisher.filterExecutionStatuses("failed")
	assert.Len(t, failedEvents, 1, "agent should emit execution.status: failed on MCP error")
	assert.Contains(t, failedEvents[0].ErrorMessage, "nonexistent-server")
	assert.Equal(t, 1, failedEvents[0].AgentIndex, "single agent should have agent_index=1")
}

func TestExecutor_AgentCreationFailureEmitsTerminalStatus(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:   "investigation",
				Agents: []config.StageAgentConfig{{Name: "BadAgent"}},
			},
		},
	}

	// LLM should never be called.
	llm := &mockLLMClient{}

	// Register "BadAgent" with an unsupported agent type so that
	// ResolveAgentConfig succeeds but CreateAgent (→ CreateController) fails.
	maxIter := 1
	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"BadAgent": {
				Type:          config.AgentType("unsupported-type"),
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry: config.NewChainRegistry(map[string]*config.ChainConfig{
			"test-chain": chain,
		}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Error(), "failed to create agent")

	// Verify DB: execution record exists and is failed.
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, agentexecution.StatusFailed, execs[0].Status)

	// Verify execution.status events: active → failed.
	execStatuses := publisher.getExecutionStatuses()
	require.Len(t, execStatuses, 2, "expected 2 execution.status events (active + failed)")

	activeEvents := publisher.filterExecutionStatuses("active")
	assert.Len(t, activeEvents, 1, "agent should emit execution.status: active at startup")

	failedEvents := publisher.filterExecutionStatuses("failed")
	assert.Len(t, failedEvents, 1, "agent should emit execution.status: failed on creation error")
	assert.Contains(t, failedEvents[0].ErrorMessage, "failed to create agent")
	assert.Equal(t, 1, failedEvents[0].AgentIndex, "single agent should have agent_index=1")
}

func TestExecutor_ResolveFailureStoresPairedBackend(t *testing.T) {
	// Stage names a provider without a sibling backend. ResolveAgentConfig
	// fails (unknown provider), but the failed execution record must still
	// store langchain — not defaults.llm_backend google-native.
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 1
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent", LLMProvider: "missing-provider"},
				},
			},
		},
	}

	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendNativeGemini,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"TestAgent": {
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type: config.AgentTypeExecSummary,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry: config.NewChainRegistry(map[string]*config.ChainConfig{
			"test-chain": chain,
		}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, &mockLLMClient{}, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusFailed, result.Status)
	require.NotNil(t, result.Error)
	assert.Contains(t, result.Error.Error(), "failed to resolve agent config")

	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, agentexecution.StatusFailed, execs[0].Status)
	require.NotNil(t, execs[0].LlmProvider)
	assert.Equal(t, "missing-provider", *execs[0].LlmProvider)
	assert.Equal(t, string(config.LLMBackendLangChain), execs[0].LlmBackend)
}

// ────────────────────────────────────────────────────────────
// Orchestrator integration tests
// ────────────────────────────────────────────────────────────

// routingMockLLM routes LLM calls to different response lists based on
// whether the input messages contain the sub-agent "## Task" marker.
// This makes orchestrator integration tests deterministic despite
// concurrent goroutines.
type routingMockLLM struct {
	mu               sync.Mutex
	orchestratorResp []mockLLMResponse
	subAgentResp     []mockLLMResponse
	orchestratorIdx  int
	subAgentIdx      int
}

func (m *routingMockLLM) Generate(_ context.Context, input *agent.GenerateInput) (<-chan agent.Chunk, error) {
	isSubAgent := false
	for _, msg := range input.Messages {
		if strings.Contains(msg.Content, "## Task") {
			isSubAgent = true
			break
		}
	}

	m.mu.Lock()
	var resp mockLLMResponse
	if isSubAgent {
		if m.subAgentIdx >= len(m.subAgentResp) {
			m.mu.Unlock()
			return nil, fmt.Errorf("no more sub-agent mock responses (call %d)", m.subAgentIdx+1)
		}
		resp = m.subAgentResp[m.subAgentIdx]
		m.subAgentIdx++
	} else {
		if m.orchestratorIdx >= len(m.orchestratorResp) {
			m.mu.Unlock()
			return nil, fmt.Errorf("no more orchestrator mock responses (call %d)", m.orchestratorIdx+1)
		}
		resp = m.orchestratorResp[m.orchestratorIdx]
		m.orchestratorIdx++
	}
	m.mu.Unlock()

	if resp.err != nil {
		return nil, resp.err
	}

	ch := make(chan agent.Chunk, len(resp.chunks))
	for _, c := range resp.chunks {
		ch <- c
	}
	close(ch)
	return ch, nil
}

func (m *routingMockLLM) Close() error { return nil }

func TestExecutor_OrchestratorDispatchesSubAgent(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 10
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "orchestrate",
				Agents: []config.StageAgentConfig{
					{
						Name:      "OrchestratorAgent",
						SubAgents: config.SubAgentRefs{{Name: "GeneralWorker"}},
					},
				},
			},
		},
	}

	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"OrchestratorAgent": {
				Description:   "Test orchestrator",
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			"GeneralWorker": {
				Description:   "General-purpose worker for analysis",
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type:       config.AgentTypeExecSummary,
				LLMBackend: config.LLMBackendLangChain,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry: config.NewChainRegistry(map[string]*config.ChainConfig{
			"test-chain": chain,
		}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	// The orchestrator loop timing is non-deterministic: the sub-agent may
	// complete before or after the orchestrator's 2nd LLM call. Provide
	// responses for both paths — each text response carries the final answer
	// so the assert passes regardless of scheduling order.
	//
	// Fast sub-agent (2 orchestrator calls):
	//   iter 1: dispatch_agent → sub-agent starts & completes
	//   iter 2: drain picks up result → LLM call 2 → text (final) → stop
	//
	// Slow sub-agent (3 orchestrator calls):
	//   iter 1: dispatch_agent → sub-agent still running
	//   iter 2: drain empty → LLM call 2 → text → HasPending → wait → result → continue
	//   iter 3: LLM call 3 → text (final) → stop
	llm := &routingMockLLM{
		orchestratorResp: []mockLLMResponse{
			// Orchestrator call 1: dispatch a sub-agent
			{chunks: []agent.Chunk{
				&agent.ToolCallChunk{
					CallID:    "call-1",
					Name:      "dispatch_agent",
					Arguments: `{"name":"GeneralWorker","task":"Analyze the alert data for root cause"}`,
				},
			}},
			// Orchestrator call 2: final analysis (fast path) or intermediate (slow path)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Root cause: memory pressure on pod-1 based on sub-agent analysis."},
			}},
			// Orchestrator call 3: final analysis (slow path only — unused in fast path)
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Root cause: memory pressure on pod-1 based on sub-agent analysis."},
			}},
			// Exec summary: exec_summary stage single-shot call
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Executive summary of orchestrator investigation."},
			}},
		},
		subAgentResp: []mockLLMResponse{
			// Sub-agent call 1: return analysis
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Found memory pressure on pod-1, OOMKilled 3 times."},
			}},
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Contains(t, result.FinalAnalysis, "memory pressure")
	assert.Nil(t, result.Error)

	// Verify stages: orchestrate + exec_summary
	stages, err := entClient.Stage.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 2)
	assert.Equal(t, "orchestrate", stages[0].StageName)
	assert.Equal(t, stage.StatusCompleted, stages[0].Status)

	// Verify AgentExecution records: orchestrator + sub-agent + exec_summary
	execs, err := entClient.AgentExecution.Query().All(context.Background())
	require.NoError(t, err)
	require.Len(t, execs, 3, "expected orchestrator + 1 sub-agent + exec_summary execution")

	var orchestratorExec, subAgentExec *ent.AgentExecution
	for _, e := range execs {
		switch e.AgentName {
		case "OrchestratorAgent":
			orchestratorExec = e
		case "GeneralWorker":
			subAgentExec = e
			// ExecSummaryAgent is ignored here — verified separately
		}
	}
	require.NotNil(t, orchestratorExec, "orchestrator execution should exist")
	require.NotNil(t, subAgentExec, "sub-agent execution should exist")

	// Orchestrator has no parent
	assert.Nil(t, orchestratorExec.ParentExecutionID, "orchestrator should have no parent")
	assert.Equal(t, agentexecution.StatusCompleted, orchestratorExec.Status)

	// Sub-agent links to orchestrator
	require.NotNil(t, subAgentExec.ParentExecutionID, "sub-agent should have parent_execution_id")
	assert.Equal(t, orchestratorExec.ID, *subAgentExec.ParentExecutionID)
	assert.Equal(t, agentexecution.StatusCompleted, subAgentExec.Status)

	// Sub-agent has task set
	require.NotNil(t, subAgentExec.Task, "sub-agent should have task")
	assert.Equal(t, "Analyze the alert data for root cause", *subAgentExec.Task)

	// Verify task_assigned timeline event for sub-agent
	taskEvents, err := entClient.TimelineEvent.Query().
		Where(timelineevent.EventTypeEQ(timelineevent.EventTypeTaskAssigned)).
		All(context.Background())
	require.NoError(t, err)
	require.Len(t, taskEvents, 1, "should have one task_assigned event")
	assert.Equal(t, "Analyze the alert data for root cause", taskEvents[0].Content)

	// Verify final_analysis timeline events (orchestrator + sub-agent each have one)
	finalEvents, err := entClient.TimelineEvent.Query().
		Where(timelineevent.EventTypeEQ(timelineevent.EventTypeFinalAnalysis)).
		All(context.Background())
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(finalEvents), 1, "should have at least 1 final_analysis event")
}

func TestExecutor_ActionStageChain(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 1
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "take-action",
				Agents: []config.StageAgentConfig{
					{Name: "ActionAgent"},
				},
			},
		},
	}

	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"TestAgent": {
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			"ActionAgent": {
				Type:          config.AgentTypeAction,
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type:       config.AgentTypeExecSummary,
				LLMBackend: config.LLMBackendLangChain,
			},
			config.AgentNameCompose: {
				Type:       config.AgentTypeCompose,
				LLMBackend: config.LLMBackendLangChain,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry:     config.NewChainRegistry(map[string]*config.ChainConfig{"test-chain": chain}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			// Stage 1: investigation
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Classification: MALICIOUS. Confidence: HIGH. Evidence: unauthorized access from IP 10.0.0.5."},
			}},
			// Stage 2: action
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Classification: MALICIOUS. Confidence: HIGH. Evidence: unauthorized access from IP 10.0.0.5.\n\n## Actions Taken\nSuspended workload per security policy. Reasoning: high-confidence malicious classification.\nYES"},
			}},
			// Compose
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "COMPOSE-AMENDED-REPORT"},
			}},
			// Exec summary
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Security incident detected and remediated."},
			}},
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Nil(t, result.Error)

	// Verify Stage DB records: investigation + action + compose + exec_summary
	stages, err := entClient.Stage.Query().
		Order(ent.Asc(stage.FieldStageIndex)).
		All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 4)

	assert.Equal(t, "investigation", stages[0].StageName)
	assert.Equal(t, stage.StageTypeInvestigation, stages[0].StageType)

	assert.Equal(t, "take-action", stages[1].StageName)
	assert.Equal(t, stage.StageTypeAction, stages[1].StageType)
	require.NotNil(t, stages[1].ActionsExecuted, "action stage should have actions_executed set")
	assert.True(t, *stages[1].ActionsExecuted, "action stage should report actions_executed=true")

	assert.Equal(t, "take-action - Amended Report", stages[2].StageName)
	assert.Equal(t, stage.StageTypeCompose, stages[2].StageType)
	require.NotNil(t, stages[2].ReferencedStageID)
	assert.Equal(t, stages[1].ID, *stages[2].ReferencedStageID)

	assert.Equal(t, "Executive Summary", stages[3].StageName)
	assert.Equal(t, stage.StageTypeExecSummary, stages[3].StageType)

	assert.Equal(t, "COMPOSE-AMENDED-REPORT", result.FinalAnalysis)

	// Verify YES/NO marker was stripped from action stage timeline events
	actionTimeline, err := entClient.TimelineEvent.Query().
		Where(
			timelineevent.StageID(stages[1].ID),
			timelineevent.EventTypeIn(timelineevent.EventTypeFinalAnalysis, timelineevent.EventTypeLlmResponse),
		).
		All(context.Background())
	require.NoError(t, err)
	for _, evt := range actionTimeline {
		assert.NotRegexp(t, `(?m)^\s*(YES|NO)\s*$`, evt.Content,
			"action stage %s timeline event should have YES/NO marker stripped", evt.EventType)
		assert.Contains(t, evt.Content, "Actions Taken", "action stage timeline event should still contain the analysis")
	}

	// Verify stage events carry correct stage_type from the first event
	var actionStarted, actionCompleted bool
	for _, ss := range publisher.stageStatuses {
		if ss.StageName == "take-action" {
			assert.Equal(t, "action", ss.StageType, "action stage events should have stage_type=action")
			if ss.Status == events.StageStatusStarted {
				actionStarted = true
			}
			if ss.Status == events.StageStatusCompleted {
				actionCompleted = true
			}
		}
	}
	assert.True(t, actionStarted, "should have action stage started event")
	assert.True(t, actionCompleted, "should have action stage completed event")

	// Verify context flow: action stage receives investigation context
	require.GreaterOrEqual(t, len(llm.capturedInputs), 2)
	actionInput := llm.capturedInputs[1]
	var foundInvestigationContext bool
	for _, msg := range actionInput.Messages {
		if strings.Contains(msg.Content, "MALICIOUS") && strings.Contains(msg.Content, "unauthorized access") {
			foundInvestigationContext = true
			break
		}
	}
	assert.True(t, foundInvestigationContext, "action stage should receive investigation findings in context")

	// Verify action stage prompt has safety preamble
	var foundSafetyPreamble bool
	for _, msg := range actionInput.Messages {
		if strings.Contains(msg.Content, "Action Agent Safety Guidelines") {
			foundSafetyPreamble = true
			break
		}
	}
	assert.True(t, foundSafetyPreamble, "action stage should have safety preamble in system prompt")

	// Compose receives both the snapshotted investigation report and the action memo.
	require.GreaterOrEqual(t, len(llm.capturedInputs), 3)
	composeInput := llm.capturedInputs[2]
	var foundUpstream, foundActionMemo, foundComposeSystem bool
	for _, msg := range composeInput.Messages {
		if msg.Role == agent.RoleSystem && strings.Contains(msg.Content, "copy-editor") {
			foundComposeSystem = true
		}
		if strings.Contains(msg.Content, "unauthorized access from IP 10.0.0.5") {
			foundUpstream = true
		}
		if strings.Contains(msg.Content, "Suspended workload per security policy") {
			foundActionMemo = true
		}
	}
	assert.True(t, foundComposeSystem, "compose call should use the compose system prompt")
	assert.True(t, foundUpstream, "compose should receive the investigation report")
	assert.True(t, foundActionMemo, "compose should receive the action memo")

	// Verify exec summary receives the compose amended report (not the raw action memo)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 4)
	execSummaryInput := llm.capturedInputs[3]
	var foundComposeContent, foundRawMemo bool
	for _, msg := range execSummaryInput.Messages {
		if strings.Contains(msg.Content, "COMPOSE-AMENDED-REPORT") {
			foundComposeContent = true
		}
		if strings.Contains(msg.Content, "Suspended workload per security policy") {
			foundRawMemo = true
		}
	}
	assert.True(t, foundComposeContent, "exec summary should receive the compose amended report")
	assert.False(t, foundRawMemo, "exec summary should not receive the raw action memo")
}

func TestExecutor_ActionStageNoActionsTaken(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 1
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name: "investigation",
				Agents: []config.StageAgentConfig{
					{Name: "TestAgent"},
				},
			},
			{
				Name: "take-action",
				Agents: []config.StageAgentConfig{
					{Name: "ActionAgent"},
				},
			},
		},
	}

	cfg := &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"TestAgent": {
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			"ActionAgent": {
				Type:          config.AgentTypeAction,
				LLMBackend:    config.LLMBackendLangChain,
				MaxIterations: &maxIter,
			},
			config.AgentNameExecSummary: {
				Type:       config.AgentTypeExecSummary,
				LLMBackend: config.LLMBackendLangChain,
			},
			config.AgentNameCompose: {
				Type:       config.AgentTypeCompose,
				LLMBackend: config.LLMBackendLangChain,
			},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {
				Type:  config.LLMProviderTypeGoogle,
				Model: "test-model",
			},
		}),
		ChainRegistry:     config.NewChainRegistry(map[string]*config.ChainConfig{"test-chain": chain}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}

	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Classification: BENIGN. Confidence: HIGH. No malicious activity detected."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "No automated remediation warranted. Evidence does not support action.\nNO"},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "COMPOSE-NO-ACTION-REPORT"},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "No security incident. Investigation complete."},
			}},
		},
	}

	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Nil(t, result.Error)

	stages, err := entClient.Stage.Query().
		Order(ent.Asc(stage.FieldStageIndex)).
		All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 4)

	assert.Equal(t, "take-action", stages[1].StageName)
	assert.Equal(t, stage.StageTypeAction, stages[1].StageType)
	require.NotNil(t, stages[1].ActionsExecuted, "action stage should have actions_executed set")
	assert.False(t, *stages[1].ActionsExecuted, "action stage should report actions_executed=false when no actions taken")

	assert.Equal(t, "take-action - Amended Report", stages[2].StageName)
	assert.Equal(t, stage.StageTypeCompose, stages[2].StageType)
	assert.Equal(t, "COMPOSE-NO-ACTION-REPORT", result.FinalAnalysis)

	// Verify NO marker was stripped from timeline events
	noActionTimeline, err := entClient.TimelineEvent.Query().
		Where(
			timelineevent.StageID(stages[1].ID),
			timelineevent.EventTypeIn(timelineevent.EventTypeFinalAnalysis, timelineevent.EventTypeLlmResponse),
		).
		All(context.Background())
	require.NoError(t, err)
	for _, evt := range noActionTimeline {
		assert.NotRegexp(t, `(?m)^\s*(YES|NO)\s*$`, evt.Content,
			"action stage %s timeline event should have YES/NO marker stripped", evt.EventType)
	}
}

func actionComposeTestConfig(chain *config.ChainConfig, extraAgents map[string]*config.AgentConfig) *config.Config {
	maxIter := 1
	agents := map[string]*config.AgentConfig{
		"TestAgent": {
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		"ActionAgent": {
			Type:          config.AgentTypeAction,
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		config.AgentNameExecSummary: {
			Type:       config.AgentTypeExecSummary,
			LLMBackend: config.LLMBackendLangChain,
		},
		config.AgentNameCompose: {
			Type:       config.AgentTypeCompose,
			LLMBackend: config.LLMBackendLangChain,
		},
		config.AgentNameSynthesis: {
			Type:          config.AgentTypeSynthesis,
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
	}
	for name, cfg := range extraAgents {
		agents[name] = cfg
	}
	return &config.Config{
		Defaults: &config.Defaults{
			LLMProvider:   "test-provider",
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
		AgentRegistry: config.NewAgentRegistry(agents),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		}),
		ChainRegistry:     config.NewChainRegistry(map[string]*config.ChainConfig{"test-chain": chain}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
		LabelMaps: map[string]config.LabelMap{
			config.LabelMapBuiltin: config.BuiltinLabelMap(),
		},
	}
}

func investigationThenActionChain() *config.ChainConfig {
	return &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{Name: "investigation", Agents: []config.StageAgentConfig{{Name: "TestAgent"}}},
			{Name: "take-action", Agents: []config.StageAgentConfig{{Name: "ActionAgent"}}},
		},
	}
}

func assertComposeConcatOnTimeline(t *testing.T, client *ent.Client, composeStageID, want string) {
	t.Helper()
	events, err := client.TimelineEvent.Query().
		Where(
			timelineevent.StageID(composeStageID),
			timelineevent.EventTypeEQ(timelineevent.EventTypeFinalAnalysis),
		).
		All(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, events, "compose stage should persist concat as a final_analysis timeline event")
	found := false
	for _, evt := range events {
		if evt.Content == want {
			found = true
			break
		}
	}
	assert.True(t, found, "compose timeline final_analysis should equal fail-open concat")
}

func TestExecutor_ActionOnlyChainSkipsCompose(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{Name: "take-action", Agents: []config.StageAgentConfig{{Name: "ActionAgent"}}},
		},
	}
	cfg := actionComposeTestConfig(chain, nil)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO-ONLY"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary of action-only chain."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "ACTION-MEMO-ONLY", result.FinalAnalysis)

	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 2)
	assert.Equal(t, stage.StageTypeAction, stages[0].StageType)
	assert.Equal(t, stage.StageTypeExecSummary, stages[1].StageType)
}

func TestExecutor_ActionOnlyConsecutiveStagesSkipCompose(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{Name: "take-action-1", Agents: []config.StageAgentConfig{{Name: "ActionAgent"}}},
			{Name: "take-action-2", Agents: []config.StageAgentConfig{{Name: "ActionAgent"}}},
		},
	}
	cfg := actionComposeTestConfig(chain, nil)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO-1"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO-2"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary of consecutive action-only chain."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "ACTION-MEMO-2", result.FinalAnalysis)

	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 3)
	assert.Equal(t, stage.StageTypeAction, stages[0].StageType)
	assert.Equal(t, stage.StageTypeAction, stages[1].StageType)
	assert.Equal(t, stage.StageTypeExecSummary, stages[2].StageType)
}

func TestExecutor_ComposeLLMFailureConcatAndContinues(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := investigationThenActionChain()
	cfg := actionComposeTestConfig(chain, nil)
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO"}}},
			{err: fmt.Errorf("compose LLM failed")},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary after compose failure."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Nil(t, result.Error)
	assert.Equal(t, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"), result.FinalAnalysis)

	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 4)
	assert.Equal(t, stage.StageTypeCompose, stages[2].StageType)
	assert.Equal(t, stage.StatusFailed, stages[2].Status)
	assert.Equal(t, stage.StageTypeExecSummary, stages[3].StageType)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 4)
	assertComposeConcatOnTimeline(t, entClient, stages[2].ID, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"))
}

func TestExecutor_ComposeEmptyOutputConcat(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := investigationThenActionChain()
	cfg := actionComposeTestConfig(chain, nil)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "   "}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "   "}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "   "}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary after empty compose."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"), result.FinalAnalysis)

	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 4)
	assert.Equal(t, stage.StatusFailed, stages[2].Status)
	assertComposeConcatOnTimeline(t, entClient, stages[2].ID, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"))
}

func TestExecutor_ComposeUsesChainComposeProvider(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := investigationThenActionChain()
	chain.Compose = &config.JobPairing{LLMProvider: "compose-provider"}
	cfg := actionComposeTestConfig(chain, nil)
	cfg.LLMProviderRegistry = config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
		"test-provider":    {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		"compose-provider": {Type: config.LLMProviderTypeGoogle, Model: "compose-model"},
	})
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "COMPOSE-OUT"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary after compose."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 3)

	actionInput := llm.capturedInputs[1]
	require.NotNil(t, actionInput.Config)
	assert.Equal(t, "test-model", actionInput.Config.Model)

	composeInput := llm.capturedInputs[2]
	require.NotNil(t, composeInput.Config)
	assert.Equal(t, "compose-model", composeInput.Config.Model)
}

func TestExecutor_ComposeDoesNotInheritActionStageFallbackList(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := investigationThenActionChain()
	chain.Stages[1].FallbackList = "stage-leak"
	cfg := actionComposeTestConfig(chain, nil)
	cfg.Defaults.Compose = &config.JobPairing{FallbackList: "compose-ok"}
	cfg.FallbackLists = map[string][]config.FallbackProviderEntry{
		"stage-leak": {{Provider: "stage-fb"}},
		"compose-ok": {{Provider: "compose-fb"}},
	}
	cfg.LLMProviderRegistry = config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
		"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		"stage-fb":      {Type: config.LLMProviderTypeGoogle, Model: "stage-fb-model"},
		"compose-fb":    {Type: config.LLMProviderTypeGoogle, Model: "compose-fb-model"},
	})
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO"}}},
			{err: fmt.Errorf("compose primary failed")},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "COMPOSE-OUT"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary after compose fallback."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "COMPOSE-OUT", result.FinalAnalysis)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 4)
	assert.Equal(t, "test-model", llm.capturedInputs[2].Config.Model)
	assert.Equal(t, "compose-fb-model", llm.capturedInputs[3].Config.Model,
		"compose fallback must walk compose_fallback_list, not the action stage list")
}

func TestExecutor_ExecSummaryDoesNotInheritInvestigationStageFallbackList(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{{
			Name:         "investigation",
			FallbackList: "stage-leak",
			Agents:       []config.StageAgentConfig{{Name: "TestAgent"}},
		}},
	}
	cfg := testConfig("test-chain", chain)
	cfg.Defaults.ExecutiveSummary = &config.JobPairing{FallbackList: "exec-ok"}
	cfg.FallbackLists = map[string][]config.FallbackProviderEntry{
		"stage-leak": {{Provider: "stage-fb"}},
		"exec-ok":    {{Provider: "exec-fb"}},
	}
	cfg.LLMProviderRegistry = config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
		"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		"stage-fb":      {Type: config.LLMProviderTypeGoogle, Model: "stage-fb-model"},
		"exec-fb":       {Type: config.LLMProviderTypeGoogle, Model: "exec-fb-model"},
	})
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Investigation complete."}}},
			{err: fmt.Errorf("exec summary primary failed")},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary from dedicated list."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(t.Context(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "Exec summary from dedicated list.", result.ExecutiveSummary)
	require.GreaterOrEqual(t, len(llm.capturedInputs), 3)
	assert.Equal(t, "test-model", llm.capturedInputs[1].Config.Model)
	assert.Equal(t, "exec-fb-model", llm.capturedInputs[2].Config.Model,
		"exec summary fallback must walk executive_summary_fallback_list, not the investigation stage list")
}

func TestExecutor_ComposeCancelDoesNotConcatComplete(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	chain := investigationThenActionChain()
	cfg := actionComposeTestConfig(chain, nil)
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO"}}},
			{err: context.Canceled},
		},
	}
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resultCh := make(chan *ExecutionResult, 1)
	go func() {
		resultCh <- executor.Execute(ctx, session)
	}()

	timeout := time.After(5 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			if publisher.hasStageStatus("take-action - Amended Report", events.StageStatusStarted) ||
				publisher.hasStageStatus("take-action", events.StageStatusCompleted) {
				cancel()
				result := <-resultCh
				require.NotNil(t, result)
				assert.Contains(t, []alertsession.Status{
					alertsession.StatusCancelled,
					alertsession.StatusFailed,
				}, result.Status)
				assert.NotEqual(t, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"), result.FinalAnalysis)
				return
			}
		case result := <-resultCh:
			require.NotNil(t, result)
			assert.Contains(t, []alertsession.Status{
				alertsession.StatusCancelled,
				alertsession.StatusFailed,
			}, result.Status)
			assert.NotEqual(t, formatComposeConcat("INV-UPSTREAM", "ACTION-MEMO"), result.FinalAnalysis)
			return
		case <-timeout:
			t.Fatal("timed out waiting for compose cancel")
		}
	}
}

func TestExecutor_ParallelActionComposeUsesSynthesisMemo(t *testing.T) {
	entClient, _ := util.SetupTestDatabase(t)

	maxIter := 1
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{Name: "investigation", Agents: []config.StageAgentConfig{{Name: "TestAgent"}}},
			{Name: "take-action", Agents: []config.StageAgentConfig{
				{Name: "ActionAgent"},
				{Name: "ActionAgent2"},
			}},
		},
	}
	cfg := actionComposeTestConfig(chain, map[string]*config.AgentConfig{
		"ActionAgent2": {
			Type:          config.AgentTypeAction,
			LLMBackend:    config.LLMBackendLangChain,
			MaxIterations: &maxIter,
		},
	})
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "INV-UPSTREAM"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO-1"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "ACTION-MEMO-2"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "SYNTH-ACTION-BLOB"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "COMPOSE-FROM-SYNTH"}}},
			{chunks: []agent.Chunk{&agent.TextChunk{Content: "Exec summary of parallel action."}}},
		},
	}
	executor := NewRealSessionExecutor(cfg, entClient, llm, &testEventPublisher{}, nil, nil, nil, nil)
	session := createExecutorTestSession(t, entClient, "test-chain")

	result := executor.Execute(context.Background(), session)
	require.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Equal(t, "COMPOSE-FROM-SYNTH", result.FinalAnalysis)

	stages, err := entClient.Stage.Query().Order(ent.Asc(stage.FieldStageIndex)).All(context.Background())
	require.NoError(t, err)
	require.Len(t, stages, 5) // investigation, action, action-synthesis, compose, exec summary
	assert.Equal(t, stage.StageTypeAction, stages[1].StageType)
	assert.Equal(t, stage.StageTypeSynthesis, stages[2].StageType)
	assert.Equal(t, stage.StageTypeCompose, stages[3].StageType)
	require.NotNil(t, stages[3].ReferencedStageID)
	assert.Equal(t, stages[1].ID, *stages[3].ReferencedStageID)

	require.GreaterOrEqual(t, len(llm.capturedInputs), 5)
	composeInput := llm.capturedInputs[4]
	var sawUpstream, sawSynthMemo bool
	for _, msg := range composeInput.Messages {
		if strings.Contains(msg.Content, "INV-UPSTREAM") {
			sawUpstream = true
		}
		if strings.Contains(msg.Content, "SYNTH-ACTION-BLOB") {
			sawSynthMemo = true
		}
	}
	assert.True(t, sawUpstream, "compose should receive investigation upstream snapshotted before action synthesis")
	assert.True(t, sawSynthMemo, "compose memo should be the action synthesis blob")
}

func TestExecutor_MemoryEnabled_BriefingAndRecallTool(t *testing.T) {
	entClient, db := util.SetupTestDatabase(t)
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `ALTER TABLE investigation_memories ADD COLUMN IF NOT EXISTS embedding vector(3)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `ALTER TABLE investigation_memories ADD COLUMN IF NOT EXISTS search_vector tsvector GENERATED ALWAYS AS (to_tsvector('simple', content)) STORED`)
	require.NoError(t, err)

	memCfg := &config.MemoryConfig{
		Enabled:   true,
		MaxInject: 5,
		Embedding: config.EmbeddingConfig{Dimensions: 3},
	}
	embedder := &fixedEmbedder{vec: []float32{1, 0, 0}}
	memSvc := memory.NewService(entClient, db, embedder, memCfg)

	chainID := "mem-exec-chain"
	chain := &config.ChainConfig{
		AlertTypes: []string{"test-alert"},
		Stages: []config.StageConfig{
			{
				Name:   "investigation",
				Agents: []config.StageAgentConfig{{Name: "TestAgent"}},
			},
		},
	}

	// Seed a memory via a source session so FindSimilarWithBoosts can find it.
	sourceSession, err := entClient.AlertSession.Create().
		SetID(uuid.New().String()).
		SetAlertData("historical alert").
		SetAgentType("test").
		SetAlertType("test-alert").
		SetChainID(chainID).
		SetStatus(alertsession.StatusCompleted).
		SetAuthor("test").
		Save(ctx)
	require.NoError(t, err)

	alertType := "test-alert"
	err = memSvc.ApplyReflectorActions(ctx, "default", sourceSession.ID, &alertType, &chainID,
		&memory.ReflectorResult{Create: []memory.ReflectorCreateAction{
			{Content: "Check PgBouncer connection pool health", Category: "procedural", Valence: "positive"},
		}})
	require.NoError(t, err)

	// Two LLM calls: investigation agent (1 iteration) + exec_summary.
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Everything looks healthy."},
			}},
			{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "Summary: all good."},
			}},
		},
	}

	cfg := testConfig(chainID, chain)
	publisher := &testEventPublisher{}
	executor := NewRealSessionExecutor(cfg, entClient, llm, publisher, nil, nil, memSvc, memCfg)
	session := createExecutorTestSession(t, entClient, chainID)

	result := executor.Execute(context.Background(), session)

	require.NotNil(t, result)
	assert.Equal(t, alertsession.StatusCompleted, result.Status)
	assert.Nil(t, result.Error)

	// The investigation agent (call 0) should have Tier 4 memory injection.
	llm.mu.Lock()
	require.GreaterOrEqual(t, len(llm.capturedInputs), 2, "expected at least 2 LLM calls (investigation + exec_summary)")
	investigationInput := llm.capturedInputs[0]
	execSummaryInput := llm.capturedInputs[1]
	llm.mu.Unlock()

	// Verify: investigation system prompt includes Tier 4 memories.
	var investigationSystemPrompt string
	for _, m := range investigationInput.Messages {
		if m.Role == agent.RoleSystem {
			investigationSystemPrompt = m.Content
			break
		}
	}
	assert.Contains(t, investigationSystemPrompt, "Lessons from Past Investigations",
		"investigation agent must have Tier 4 memory injection")
	assert.Contains(t, investigationSystemPrompt, "Check PgBouncer connection pool health")

	// Verify: recall tool is available to the investigation agent.
	var hasRecallTool bool
	for _, tool := range investigationInput.Tools {
		if tool.Name == memory.ToolRecallPastInvestigations {
			hasRecallTool = true
			break
		}
	}
	assert.True(t, hasRecallTool, "investigation agent must expose recall_past_investigations tool")

	// Verify: exec_summary agent does NOT get Tier 4 injection or recall tool.
	var execSummarySystemPrompt string
	for _, m := range execSummaryInput.Messages {
		if m.Role == agent.RoleSystem {
			execSummarySystemPrompt = m.Content
			break
		}
	}
	assert.NotContains(t, execSummarySystemPrompt, "Lessons from Past Investigations",
		"exec_summary agent must NOT have Tier 4 memory injection")

	var execSummaryHasRecall bool
	for _, tool := range execSummaryInput.Tools {
		if tool.Name == memory.ToolRecallPastInvestigations {
			execSummaryHasRecall = true
			break
		}
	}
	assert.False(t, execSummaryHasRecall, "exec_summary agent must NOT have recall_past_investigations tool")

	// Verify: injected memory IDs are recorded on the session.
	updatedSession, err := entClient.AlertSession.Get(ctx, session.ID)
	require.NoError(t, err)
	injectedIDs, err := updatedSession.QueryInjectedMemories().IDs(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, injectedIDs, "session should have injected memory IDs recorded via Ent edge")
}
