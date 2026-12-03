package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent/agentexecution"
	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/events"
	"github.com/codeready-toolchain/tarsy/pkg/mcp"
	"github.com/codeready-toolchain/tarsy/pkg/models"
	"github.com/codeready-toolchain/tarsy/pkg/services"
	testdb "github.com/codeready-toolchain/tarsy/test/database"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ─── Channel mechanics tests (no DB) ────────────────────────────────────────

func TestSubAgentRunner_TryGetNext_Empty(t *testing.T) {
	r := newMinimalRunner(1)
	result, ok := r.TryGetNext()
	assert.Nil(t, result)
	assert.False(t, ok)
}

func TestSubAgentRunner_TryGetNext_WithResult(t *testing.T) {
	r := newMinimalRunner(1)
	atomic.StoreInt32(&r.pending, 1)
	r.resultsCh <- &SubAgentResult{
		ExecutionID: "exec-1",
		AgentName:   "TestAgent",
		Status:      agent.ExecutionStatusCompleted,
		Result:      "done",
	}

	result, ok := r.TryGetNext()
	require.True(t, ok)
	assert.Equal(t, "exec-1", result.ExecutionID)
	assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)
	assert.False(t, r.HasPending())
}

func TestSubAgentRunner_WaitForNext_GetsResult(t *testing.T) {
	r := newMinimalRunner(1)
	atomic.StoreInt32(&r.pending, 1)

	go func() {
		time.Sleep(50 * time.Millisecond)
		r.resultsCh <- &SubAgentResult{
			ExecutionID: "exec-2",
			Status:      agent.ExecutionStatusCompleted,
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := r.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, "exec-2", result.ExecutionID)
	assert.False(t, r.HasPending())
}

func TestSubAgentRunner_WaitForNext_ContextCancelled(t *testing.T) {
	r := newMinimalRunner(1)
	atomic.StoreInt32(&r.pending, 1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result, err := r.WaitForNext(ctx)
	assert.Nil(t, result)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestSubAgentRunner_HasPending(t *testing.T) {
	r := newMinimalRunner(5)
	assert.False(t, r.HasPending())

	atomic.StoreInt32(&r.pending, 3)
	assert.True(t, r.HasPending())

	atomic.StoreInt32(&r.pending, 0)
	assert.False(t, r.HasPending())
}

func TestSubAgentRunner_CancelAll_WaitAll(t *testing.T) {
	r := newMinimalRunner(5)

	cancelled := make(chan struct{})
	ctx, ctxCancel := context.WithCancel(context.Background())
	defer ctxCancel()

	exec1 := &subAgentExecution{
		executionID: "exec-1",
		status:      agent.ExecutionStatusActive,
		cancel: func(error) {
			close(cancelled)
		},
		done: make(chan struct{}),
	}
	r.mu.Lock()
	r.executions["exec-1"] = exec1
	r.mu.Unlock()

	// Simulate goroutine completing after cancel
	go func() {
		<-cancelled
		close(exec1.done)
	}()

	r.CancelAll()

	select {
	case <-cancelled:
		// cancel was called
	case <-time.After(time.Second):
		t.Fatal("cancel was not called within timeout")
	}

	r.WaitAll(ctx)
	// If we get here, WaitAll returned successfully
}

func TestSubAgentRunner_WaitAll_ContextTimeout(t *testing.T) {
	r := newMinimalRunner(1)
	exec := &subAgentExecution{
		executionID: "stuck",
		status:      agent.ExecutionStatusActive,
		cancel:      func(error) {},
		done:        make(chan struct{}), // never closes
	}
	r.mu.Lock()
	r.executions["stuck"] = exec
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	r.WaitAll(ctx)
	// Should return after timeout without hanging
}

// ─── Dispatch validation tests (no DB) ──────────────────────────────────────

func TestSubAgentRunner_Dispatch_AgentNotFound(t *testing.T) {
	r := newMinimalRunner(5)

	_, err := r.Dispatch(context.Background(), "NonExistentAgent", "some task")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAgentNotFound)
}

func TestSubAgentRunner_Dispatch_MaxConcurrentExceeded(t *testing.T) {
	r := newMinimalRunner(1)

	// Pre-populate with an active execution to hit the limit
	r.mu.Lock()
	r.executions["existing"] = &subAgentExecution{
		executionID: "existing",
		status:      agent.ExecutionStatusActive,
	}
	r.mu.Unlock()

	_, err := r.Dispatch(context.Background(), "TestAgent", "some task")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrMaxConcurrentAgents)
}

func TestSubAgentRunner_OverridesMap(t *testing.T) {
	registry := config.BuildSubAgentRegistry(map[string]*config.AgentConfig{
		"AgentA": {Description: "Agent A"},
		"AgentB": {Description: "Agent B"},
	})
	maxIter := 5

	t.Run("nil refs produces empty overrides", func(t *testing.T) {
		runner := NewSubAgentRunner(
			context.Background(), &SubAgentDeps{},
			"parent", "TestOrchestrator", "sess", "stg", registry,
			&OrchestratorGuardrails{MaxConcurrentAgents: 5, AgentTimeout: time.Minute},
			nil,
		)
		assert.Empty(t, runner.overrides)
	})

	t.Run("refs with overrides populates map", func(t *testing.T) {
		refs := config.SubAgentRefs{
			{Name: "AgentA", LLMProvider: "fast", MaxIterations: &maxIter},
			{Name: "AgentB"},
		}
		runner := NewSubAgentRunner(
			context.Background(), &SubAgentDeps{},
			"parent", "TestOrchestrator", "sess", "stg", registry,
			&OrchestratorGuardrails{MaxConcurrentAgents: 5, AgentTimeout: time.Minute},
			refs,
		)
		require.Len(t, runner.overrides, 2)
		assert.Equal(t, "fast", runner.overrides["AgentA"].LLMProvider)
		assert.Equal(t, 5, *runner.overrides["AgentA"].MaxIterations)
		assert.Equal(t, "", runner.overrides["AgentB"].LLMProvider)
		assert.Nil(t, runner.overrides["AgentB"].MaxIterations)
	})

	t.Run("dispatch without override uses zero-value ref", func(t *testing.T) {
		runner := NewSubAgentRunner(
			context.Background(), &SubAgentDeps{},
			"parent", "TestOrchestrator", "sess", "stg", registry,
			&OrchestratorGuardrails{MaxConcurrentAgents: 5, AgentTimeout: time.Minute},
			nil,
		)
		ref := runner.overrides["NonExistent"]
		assert.Equal(t, config.SubAgentRef{}, ref)
	})
}

// ─── Dispatch integration tests (testcontainers DB + mock agent) ────────────

func TestSubAgentRunner_Dispatch_Success(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "investigation complete",
		}, nil
	})
	defer cleanup()

	execID, err := runner.Dispatch(ctx, "TestAgent", "analyze logs")
	require.NoError(t, err)
	assert.NotEmpty(t, execID)

	result, err := runner.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, execID, result.ExecutionID)
	assert.Equal(t, "TestAgent", result.AgentName)
	assert.Equal(t, "analyze logs", result.Task)
	assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)
	assert.Equal(t, "investigation complete", result.Result)
	assert.Empty(t, result.Error)
	assert.Empty(t, result.WrapUpReason)
	assert.False(t, runner.HasPending())
}

func TestSubAgentRunner_Dispatch_CopiesWrapUpReason(t *testing.T) {
	ctx := t.Context()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "rushed report",
			WrapUpReason:  agent.WrapUpReasonTimeBudget,
		}, nil
	})
	defer cleanup()

	_, err := runner.Dispatch(ctx, "TestAgent", "analyze logs")
	require.NoError(t, err)

	result, err := runner.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)
	assert.Equal(t, "rushed report", result.Result)
	assert.Equal(t, agent.WrapUpReasonTimeBudget, result.WrapUpReason)
}

func TestSubAgentRunner_Dispatch_AgentFailure(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status: agent.ExecutionStatusFailed,
			Error:  fmt.Errorf("LLM call failed"),
		}, nil
	})
	defer cleanup()

	execID, err := runner.Dispatch(ctx, "TestAgent", "failing task")
	require.NoError(t, err)

	result, err := runner.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, execID, result.ExecutionID)
	assert.Equal(t, agent.ExecutionStatusFailed, result.Status)
}

func TestSubAgentRunner_Dispatch_AgentError(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return nil, fmt.Errorf("infrastructure failure")
	})
	defer cleanup()

	_, err := runner.Dispatch(ctx, "TestAgent", "erroring task")
	require.NoError(t, err)

	result, err := runner.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, agent.ExecutionStatusFailed, result.Status)
	assert.Contains(t, result.Error, "infrastructure failure")
}

func TestSubAgentContext(t *testing.T) {
	t.Parallel()

	t.Run("no extra cap inherits parent deadline", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithTimeout(t.Context(), time.Minute)
		t.Cleanup(cancel)
		parentDeadline, ok := parent.Deadline()
		require.True(t, ok)

		child, childCancel := subAgentContext(parent, 0, "Worker")
		t.Cleanup(childCancel)

		childDeadline, ok := child.Deadline()
		require.True(t, ok)
		assert.Equal(t, parentDeadline, childDeadline)
	})

	t.Run("no extra cap and no parent deadline has no deadline", func(t *testing.T) {
		t.Parallel()
		child, cancel := subAgentContext(t.Context(), 0, "Worker")
		t.Cleanup(cancel)

		_, ok := child.Deadline()
		assert.False(t, ok)
	})

	t.Run("short cap without parent deadline times out with cause", func(t *testing.T) {
		t.Parallel()
		child, cancel := subAgentContext(t.Context(), 20*time.Millisecond, "Worker")
		t.Cleanup(cancel)

		select {
		case <-child.Done():
		case <-time.After(time.Second):
			t.Fatal("child context did not time out")
		}
		assert.ErrorIs(t, child.Err(), context.DeadlineExceeded)
		assert.Equal(t, "sub-agent Worker timed out after 20ms", context.Cause(child).Error())
	})

	t.Run("parent sooner than cap wins without sub-agent cause", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		t.Cleanup(cancel)
		parentDeadline, ok := parent.Deadline()
		require.True(t, ok)

		child, childCancel := subAgentContext(parent, time.Hour, "Worker")
		t.Cleanup(childCancel)

		childDeadline, ok := child.Deadline()
		require.True(t, ok)
		assert.Equal(t, parentDeadline, childDeadline)

		select {
		case <-child.Done():
		case <-time.After(time.Second):
			t.Fatal("child context did not inherit parent timeout")
		}
		assert.ErrorIs(t, child.Err(), context.DeadlineExceeded)
		assert.Equal(t, context.DeadlineExceeded, context.Cause(child))
	})

	t.Run("expired parent is inherited not wrapped", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
		t.Cleanup(cancel)
		<-parent.Done()

		child, childCancel := subAgentContext(parent, time.Hour, "Worker")
		t.Cleanup(childCancel)

		require.Error(t, child.Err())
		assert.Equal(t, context.Cause(parent), context.Cause(child))
		assert.NotEqual(t, "sub-agent Worker timed out after 1h0m0s", context.Cause(child).Error())
	})

	t.Run("cap shorter than remaining parent applies extra timeout with cause", func(t *testing.T) {
		t.Parallel()
		parent, cancel := context.WithTimeout(t.Context(), time.Hour)
		t.Cleanup(cancel)
		parentDeadline, ok := parent.Deadline()
		require.True(t, ok)

		child, childCancel := subAgentContext(parent, 20*time.Millisecond, "Worker")
		t.Cleanup(childCancel)

		childDeadline, ok := child.Deadline()
		require.True(t, ok)
		assert.True(t, childDeadline.Before(parentDeadline))

		select {
		case <-child.Done():
		case <-time.After(time.Second):
			t.Fatal("child context did not time out")
		}
		assert.ErrorIs(t, child.Err(), context.DeadlineExceeded)
		assert.Equal(t, "sub-agent Worker timed out after 20ms", context.Cause(child).Error())
		assert.NoError(t, parent.Err())
	})

	t.Run("child cancel does not cancel parent", func(t *testing.T) {
		t.Parallel()
		parent, parentCancel := context.WithCancel(t.Context())
		t.Cleanup(parentCancel)

		child, childCancel := subAgentContext(parent, 0, "Worker")
		childCancel()

		assert.ErrorIs(t, child.Err(), context.Canceled)
		assert.NoError(t, parent.Err())
	})
}

func TestSubAgentRunner_Dispatch_Timeout(t *testing.T) {
	ctx := t.Context()
	var cause atomic.Value
	runner, cleanup := setupIntegrationRunner(t, func(runCtx context.Context) (*agent.ExecutionResult, error) {
		<-runCtx.Done()
		cause.Store(context.Cause(runCtx))
		return nil, runCtx.Err()
	})
	defer cleanup()
	runner.guardrails.AgentTimeout = 200 * time.Millisecond

	_, err := runner.Dispatch(ctx, "TestAgent", "slow task")
	require.NoError(t, err)

	result, err := runner.WaitForNext(ctx)
	require.NoError(t, err)
	assert.Equal(t, agent.ExecutionStatusTimedOut, result.Status)
	gotCause, ok := cause.Load().(error)
	require.True(t, ok)
	assert.Equal(t, "sub-agent TestAgent timed out after 200ms", gotCause.Error())
}

func TestSubAgentRunner_Dispatch_NoExtraTimeoutInheritsParent(t *testing.T) {
	parent, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	parentDeadline, ok := parent.Deadline()
	require.True(t, ok)

	var gotDeadline atomic.Value
	runner, cleanup := setupIntegrationRunner(t, func(runCtx context.Context) (*agent.ExecutionResult, error) {
		if dl, ok := runCtx.Deadline(); ok {
			gotDeadline.Store(dl)
		}
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "ok",
		}, nil
	})
	defer cleanup()
	runner.parentCtx = parent
	runner.guardrails.AgentTimeout = 0

	_, err := runner.Dispatch(t.Context(), "TestAgent", "task")
	require.NoError(t, err)

	result, err := runner.WaitForNext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)

	got, ok := gotDeadline.Load().(time.Time)
	require.True(t, ok, "sub-agent context should inherit the parent deadline")
	assert.Equal(t, parentDeadline, got)
}

func TestSubAgentRunner_Dispatch_ParentDeadlineWins(t *testing.T) {
	startedAtCh := make(chan time.Time, 1)
	var cause atomic.Value
	runner, cleanup := setupIntegrationRunner(t, func(runCtx context.Context) (*agent.ExecutionResult, error) {
		startedAtCh <- time.Now()
		<-runCtx.Done()
		cause.Store(context.Cause(runCtx))
		return nil, runCtx.Err()
	})
	defer cleanup()

	// Arm after testdb setup so CI schema creation cannot consume the deadline.
	parent, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	t.Cleanup(cancel)
	runner.parentCtx = parent
	runner.guardrails.AgentTimeout = time.Hour

	_, err := runner.Dispatch(t.Context(), "TestAgent", "slow task")
	require.NoError(t, err)

	var startedAt time.Time
	select {
	case startedAt = <-startedAtCh:
	case <-parent.Done():
		select {
		case startedAt = <-startedAtCh:
		default:
			t.Fatal("agent did not start before parent deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not start in time")
	}

	deadline, ok := parent.Deadline()
	require.True(t, ok)
	if !startedAt.Before(deadline) {
		t.Fatalf("agent started at or after parent deadline: started=%s deadline=%s", startedAt, deadline)
	}

	result, err := runner.WaitForNext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, agent.ExecutionStatusTimedOut, result.Status)

	gotCause, ok := cause.Load().(error)
	require.True(t, ok)
	assert.Equal(t, context.DeadlineExceeded, gotCause)
}

func TestSubAgentRunner_Cancel_RunningAgent(t *testing.T) {
	reason := "too slow"
	tests := []struct {
		name       string
		reason     *string
		wantStatus agent.ExecutionStatus
		wantMsg    string
		// execute overrides the default (nil, ctx.Err()) return after cancel.
		execute func(runCtx context.Context) (*agent.ExecutionResult, error)
	}{
		{name: "without reason", wantStatus: agent.ExecutionStatusCancelled, wantMsg: "Cancelled by TestOrchestrator"},
		{name: "with reason", reason: &reason, wantStatus: agent.ExecutionStatusCancelled, wantMsg: "Cancelled by TestOrchestrator: too slow"},
		{
			name:       "strips execution interrupted prefix",
			reason:     &reason,
			wantStatus: agent.ExecutionStatusCancelled,
			wantMsg:    "Cancelled by TestOrchestrator: too slow",
			execute: func(runCtx context.Context) (*agent.ExecutionResult, error) {
				// Production iterating/single-shot agents return (result, nil)
				// with Error wrapping "execution interrupted: {cause}".
				return &agent.ExecutionResult{
					Status: agent.ExecutionStatusCancelled,
					Error:  fmt.Errorf("execution interrupted: %w", context.Cause(runCtx)),
				}, nil
			},
		},
		{
			name:       "keeps failed error",
			reason:     &reason,
			wantStatus: agent.ExecutionStatusFailed,
			wantMsg:    "connection refused",
			execute: func(context.Context) (*agent.ExecutionResult, error) {
				return &agent.ExecutionResult{
					Status: agent.ExecutionStatusFailed,
					Error:  fmt.Errorf("connection refused"),
				}, nil
			},
		},
		{
			name:       "keeps completed result",
			reason:     &reason,
			wantStatus: agent.ExecutionStatusCompleted,
			execute: func(context.Context) (*agent.ExecutionResult, error) {
				return &agent.ExecutionResult{
					Status:        agent.ExecutionStatusCompleted,
					FinalAnalysis: "done",
				}, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			started := make(chan struct{})
			var gotCause atomic.Value
			runner, cleanup := setupIntegrationRunner(t, func(runCtx context.Context) (*agent.ExecutionResult, error) {
				close(started)
				<-runCtx.Done()
				gotCause.Store(context.Cause(runCtx))
				if tt.execute != nil {
					return tt.execute(runCtx)
				}
				return nil, runCtx.Err()
			})
			defer cleanup()

			publisher := &recordingEventPublisher{}
			runner.deps.EventPublisher = publisher

			execID, err := runner.Dispatch(ctx, "TestAgent", "cancellable task")
			require.NoError(t, err)

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("agent did not start in time")
			}

			status, err := runner.Cancel(execID, tt.reason)
			require.NoError(t, err)
			assert.Equal(t, "cancellation requested", status)

			result, err := runner.WaitForNext(ctx)
			require.NoError(t, err)
			assert.Equal(t, execID, result.ExecutionID)
			assert.Equal(t, tt.wantStatus, result.Status)
			assert.Equal(t, tt.wantMsg, result.Error)
			assert.NotContains(t, result.Error, "execution interrupted")

			wantCause := "Cancelled by TestOrchestrator"
			if tt.reason != nil {
				wantCause += ": too slow"
			}
			cause, ok := gotCause.Load().(error)
			require.True(t, ok)
			assert.Equal(t, wantCause, cause.Error())

			statuses := publisher.executionStatuses()
			require.NotEmpty(t, statuses)
			terminal := statuses[len(statuses)-1]
			assert.Equal(t, string(mapToEntStatus(tt.wantStatus)), terminal.Status)
			assert.Equal(t, tt.wantMsg, terminal.ErrorMessage)

			execs, err := runner.deps.StageService.GetAgentExecutions(ctx, runner.stageID)
			require.NoError(t, err)
			var found bool
			for _, e := range execs {
				if e.ID != execID {
					continue
				}
				found = true
				if tt.wantMsg == "" {
					assert.Nil(t, e.ErrorMessage)
				} else {
					require.NotNil(t, e.ErrorMessage)
					assert.Equal(t, tt.wantMsg, *e.ErrorMessage)
				}
				assert.Equal(t, mapToEntStatus(tt.wantStatus), e.Status)
			}
			assert.True(t, found, "execution should be in the stage")
		})
	}
}

func TestFormatSubAgentCancelMessage(t *testing.T) {
	reason := "too slow"
	tests := []struct {
		name   string
		parent string
		reason *string
		want   string
	}{
		{name: "actor only", parent: "SREOrchestrator", want: "Cancelled by SREOrchestrator"},
		{name: "actor and reason", parent: "SREOrchestrator", reason: &reason, want: "Cancelled by SREOrchestrator: too slow"},
		{name: "empty parent", parent: "", want: "Cancelled by orchestrator"},
		{name: "whitespace parent", parent: "  ", want: "Cancelled by orchestrator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, formatSubAgentCancelMessage(tt.parent, tt.reason))
		})
	}
}

func TestSubAgentRunner_Cancel_EmptyParentName(t *testing.T) {
	r := newMinimalRunner(5)
	r.parentAgentName = ""
	var got error
	r.mu.Lock()
	r.executions["exec-42"] = &subAgentExecution{
		executionID: "exec-42",
		status:      agent.ExecutionStatusActive,
		cancel:      func(err error) { got = err },
		done:        make(chan struct{}),
	}
	r.mu.Unlock()

	status, err := r.Cancel("exec-42", nil)
	require.NoError(t, err)
	assert.Equal(t, "cancellation requested", status)
	require.Error(t, got)
	assert.Equal(t, "Cancelled by orchestrator", got.Error())
}

func TestSubAgentRunner_Cancel_NotFound(t *testing.T) {
	r := newMinimalRunner(5)
	_, err := r.Cancel("nonexistent", nil)
	assert.ErrorIs(t, err, ErrExecutionNotFound)
}

func TestSubAgentRunner_Cancel_AlreadyCompleted(t *testing.T) {
	r := newMinimalRunner(5)
	r.mu.Lock()
	r.executions["done-exec"] = &subAgentExecution{
		executionID: "done-exec",
		status:      agent.ExecutionStatusCompleted,
		cancel:      func(error) {},
		done:        make(chan struct{}),
	}
	r.mu.Unlock()

	status, err := r.Cancel("done-exec", nil)
	require.NoError(t, err)
	assert.Contains(t, status, "already completed")
}

func TestSubAgentRunner_List(t *testing.T) {
	r := newMinimalRunner(5)
	r.mu.Lock()
	r.executions["e1"] = &subAgentExecution{
		executionID: "e1", agentName: "AgentA", task: "task A",
		status: agent.ExecutionStatusActive,
	}
	r.executions["e2"] = &subAgentExecution{
		executionID: "e2", agentName: "AgentB", task: "task B",
		status: agent.ExecutionStatusCompleted,
	}
	r.mu.Unlock()

	statuses := r.List()
	assert.Len(t, statuses, 2)

	found := make(map[string]SubAgentStatus)
	for _, s := range statuses {
		found[s.ExecutionID] = s
	}
	assert.Equal(t, agent.ExecutionStatusActive, found["e1"].Status)
	assert.Equal(t, agent.ExecutionStatusCompleted, found["e2"].Status)
}

// ─── Concurrent dispatch + result collection (integration) ──────────────────

func TestSubAgentRunner_Dispatch_ConcurrentMultipleAgents(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		time.Sleep(50 * time.Millisecond) // simulate brief work
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "done",
		}, nil
	})
	defer cleanup()

	const n = 3
	execIDs := make([]string, n)
	for i := 0; i < n; i++ {
		id, err := runner.Dispatch(ctx, "TestAgent", fmt.Sprintf("task-%d", i))
		require.NoError(t, err)
		execIDs[i] = id
	}

	// Collect all results
	collected := make(map[string]*SubAgentResult, n)
	for i := 0; i < n; i++ {
		result, err := runner.WaitForNext(ctx)
		require.NoError(t, err)
		collected[result.ExecutionID] = result
	}

	assert.Len(t, collected, n)
	for _, id := range execIDs {
		r, ok := collected[id]
		require.True(t, ok, "missing result for %s", id)
		assert.Equal(t, agent.ExecutionStatusCompleted, r.Status)
	}
	assert.False(t, runner.HasPending())
}

// ─── DB record verification (integration) ───────────────────────────────────

func TestSubAgentRunner_Dispatch_SetsParentExecutionAndTask(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "verified",
		}, nil
	})
	defer cleanup()

	execID, err := runner.Dispatch(ctx, "TestAgent", "check DB linkage")
	require.NoError(t, err)

	// Wait for the sub-agent to complete
	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	// Verify the DB record has correct parent linkage and task
	dbExec, err := runner.deps.StageService.GetAgentExecutionByID(ctx, execID)
	require.NoError(t, err)

	require.NotNil(t, dbExec.ParentExecutionID, "parent_execution_id should be set")
	assert.Equal(t, runner.parentExecID, *dbExec.ParentExecutionID)

	require.NotNil(t, dbExec.Task, "task should be set")
	assert.Equal(t, "check DB linkage", *dbExec.Task)

	assert.Equal(t, "TestAgent", dbExec.AgentName)
}

// ─── Dispatch with per-reference overrides (integration) ────────────────────

func TestSubAgentRunner_Dispatch_WithOverrides(t *testing.T) {
	ctx := context.Background()
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "done with override",
		}, nil
	})
	defer cleanup()

	// Add a second LLM provider to the config so the override is valid.
	runner.deps.Config.LLMProviderRegistry = config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
		"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		"fast-provider": {Type: config.LLMProviderTypeGoogle, Model: "fast-model"},
	})

	// Set per-reference overrides: TestAgent gets fast-provider.
	runner.overrides = map[string]config.SubAgentRef{
		"TestAgent": {Name: "TestAgent", LLMProvider: "fast-provider"},
	}

	execID, err := runner.Dispatch(ctx, "TestAgent", "overridden task")
	require.NoError(t, err)

	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	// Verify the DB record reflects the overridden provider.
	dbExec, err := runner.deps.StageService.GetAgentExecutionByID(ctx, execID)
	require.NoError(t, err)
	require.NotNil(t, dbExec.LlmProvider, "llm_provider should be set")
	assert.Equal(t, "fast-provider", *dbExec.LlmProvider,
		"execution should use overridden LLM provider, not the default")
	require.NotNil(t, dbExec.ModelName, "model_name should be set")
	assert.Equal(t, "fast-model", *dbExec.ModelName,
		"execution should persist the overridden provider's model")
}

func TestSubAgentRunner_Dispatch_CopiesFallbackList(t *testing.T) {
	ctx := context.Background()
	var captured *agent.ExecutionContext
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "done",
		}, nil
	}, func(execCtx *agent.ExecutionContext) {
		captured = execCtx
	})
	defer cleanup()

	runner.deps.Config.LLMProviderRegistry = config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
		"test-provider": {Type: config.LLMProviderTypeGoogle, Model: "test-model"},
		"fast-provider": {Type: config.LLMProviderTypeGoogle, Model: "fast-model"},
	})
	runner.deps.Config.FallbackLists = map[string][]config.FallbackProviderEntry{
		"mid": {{Provider: "fast-provider"}},
	}
	runner.overrides = map[string]config.SubAgentRef{
		"TestAgent": {Name: "TestAgent", FallbackList: "mid"},
	}

	_, err := runner.Dispatch(ctx, "TestAgent", "list override task")
	require.NoError(t, err)
	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	require.NotNil(t, captured)
	require.NotNil(t, captured.Config)
	require.Len(t, captured.Config.FallbackProviders, 1)
	assert.Equal(t, "fast-provider", captured.Config.FallbackProviders[0].Provider)
	require.Len(t, captured.Config.ResolvedFallbackProviders, 1)
	assert.Equal(t, "fast-provider", captured.Config.ResolvedFallbackProviders[0].ProviderName)
}

// ─── Execution status WS events (integration) ──────────────────────────────

func TestSubAgentRunner_Dispatch_PublishesExecutionStatusEvents(t *testing.T) {
	ctx := context.Background()
	publisher := &recordingEventPublisher{}
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "done",
		}, nil
	})
	defer cleanup()
	runner.deps.EventPublisher = publisher

	execID, err := runner.Dispatch(ctx, "TestAgent", "status event task")
	require.NoError(t, err)

	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	statuses := publisher.executionStatuses()
	require.GreaterOrEqual(t, len(statuses), 2, "expected at least active + terminal status events")

	// First event: active
	active := statuses[0]
	assert.Equal(t, execID, active.ExecutionID)
	assert.Equal(t, runner.parentExecID, active.ParentExecutionID, "active event must carry parent_execution_id")
	assert.Equal(t, runner.stageID, active.StageID)
	assert.Equal(t, string(agentexecution.StatusActive), active.Status)
	assert.Equal(t, runner.sessionID, active.SessionID)
	assert.Greater(t, active.AgentIndex, 0, "agent_index should be positive")

	// Last event: terminal (completed)
	terminal := statuses[len(statuses)-1]
	assert.Equal(t, execID, terminal.ExecutionID)
	assert.Equal(t, runner.parentExecID, terminal.ParentExecutionID, "terminal event must carry parent_execution_id")
	assert.Equal(t, string(agentexecution.StatusCompleted), terminal.Status)
}

func TestSubAgentRunner_Dispatch_PublishesFailedStatus(t *testing.T) {
	ctx := context.Background()
	publisher := &recordingEventPublisher{}
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return nil, fmt.Errorf("boom")
	})
	defer cleanup()
	runner.deps.EventPublisher = publisher

	_, err := runner.Dispatch(ctx, "TestAgent", "failing task")
	require.NoError(t, err)

	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	statuses := publisher.executionStatuses()
	require.GreaterOrEqual(t, len(statuses), 2)

	terminal := statuses[len(statuses)-1]
	assert.Equal(t, string(agentexecution.StatusFailed), terminal.Status)
	assert.NotEmpty(t, terminal.ErrorMessage)
	assert.Equal(t, runner.parentExecID, terminal.ParentExecutionID)
}

func TestSubAgentRunner_PublishSubAgentStatus_NilPublisher(t *testing.T) {
	r := newMinimalRunner(1)
	// deps.EventPublisher is nil — must not panic
	r.publishSubAgentStatus(context.Background(), "exec-1", 1, "active", "")
}

// ─── Task-assigned timeline WS event (integration) ──────────────────────────

func TestSubAgentRunner_Dispatch_PublishesTaskAssignedTimelineEvent(t *testing.T) {
	ctx := context.Background()
	publisher := &recordingEventPublisher{}
	runner, cleanup := setupIntegrationRunner(t, func(_ context.Context) (*agent.ExecutionResult, error) {
		return &agent.ExecutionResult{
			Status:        agent.ExecutionStatusCompleted,
			FinalAnalysis: "done",
		}, nil
	})
	defer cleanup()
	runner.deps.EventPublisher = publisher

	execID, err := runner.Dispatch(ctx, "TestAgent", "investigate the issue")
	require.NoError(t, err)

	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	created := publisher.timelineCreated()
	require.NotEmpty(t, created, "expected at least one timeline_event.created for task_assigned")

	var taskEvent *events.TimelineCreatedPayload
	for i := range created {
		if created[i].EventType == "task_assigned" {
			taskEvent = &created[i]
			break
		}
	}
	require.NotNil(t, taskEvent, "no task_assigned event found in published timeline events")

	assert.Equal(t, runner.sessionID, taskEvent.SessionID)
	assert.Equal(t, runner.stageID, taskEvent.StageID)
	assert.Equal(t, execID, taskEvent.ExecutionID)
	assert.Equal(t, runner.parentExecID, taskEvent.ParentExecutionID)
	assert.Equal(t, "investigate the issue", taskEvent.Content)
	assert.Equal(t, "completed", string(taskEvent.Status))
	assert.NotEmpty(t, taskEvent.EventID)
	assert.Greater(t, taskEvent.SequenceNumber, 0)
}

// ─── CancelAll idempotent ───────────────────────────────────────────────────

func TestSubAgentRunner_CancelAll_Idempotent(t *testing.T) {
	r := newMinimalRunner(5)
	r.mu.Lock()
	r.executions["e1"] = &subAgentExecution{
		executionID: "e1",
		status:      agent.ExecutionStatusActive,
		cancel:      func(error) {},
		done:        make(chan struct{}),
	}
	r.mu.Unlock()

	// First call closes closeCh and cancels
	r.CancelAll()
	// Second call must not panic (closeCh already closed)
	r.CancelAll()
}

// ─── createSubAgentToolExecutor: MCP session ID + memory wrapping ───────────

func TestCreateSubAgentToolExecutor_ForwardsExecutionID(t *testing.T) {
	var gotSessionID string
	factory := mcp.NewTestClientFactory(config.NewMCPServerRegistry(nil), func(_ *mcp.Client, mcpSessionID string) {
		gotSessionID = mcpSessionID
	})

	r := newMinimalRunner(1)
	r.deps.MCPFactory = factory
	r.sessionID = "investigation-must-not-be-used"

	cfg := &agent.ResolvedAgentConfig{
		AgentName:  "SessionWorker",
		MCPServers: []string{"cli-mcp-server"},
	}
	exec := r.createSubAgentToolExecutor(t.Context(), cfg, "sub-exec-42", slog.Default())
	require.NotNil(t, exec)
	t.Cleanup(func() { _ = exec.Close() })
	assert.Equal(t, "sub-exec-42", gotSessionID,
		"sub-agent MCP client must use sub-agent execution ID as sandbox session key")
	assert.NotEqual(t, r.sessionID, gotSessionID)
}

func TestCreateSubAgentToolExecutor_SkipsMemoryForNativeOnly(t *testing.T) {
	wrapped := false
	r := newMinimalRunner(1)
	r.deps.WrapToolExecutor = func(inner agent.ToolExecutor) agent.ToolExecutor {
		wrapped = true
		return inner
	}

	t.Run("native-only agent skips memory wrapping", func(t *testing.T) {
		wrapped = false
		cfg := &agent.ResolvedAgentConfig{
			AgentName: "WebResearcher",
			LLMProvider: &config.LLMProviderConfig{
				NativeTools: map[config.GoogleNativeTool]bool{
					config.GoogleNativeToolGoogleSearch: true,
					config.GoogleNativeToolURLContext:   true,
				},
			},
		}
		r.createSubAgentToolExecutor(t.Context(), cfg, "exec-native", slog.Default())
		assert.False(t, wrapped, "memory wrapping should be skipped for native-only agents")
	})

	t.Run("agent without native tools gets memory wrapping", func(t *testing.T) {
		wrapped = false
		cfg := &agent.ResolvedAgentConfig{
			AgentName:   "GeneralWorker",
			LLMProvider: &config.LLMProviderConfig{},
		}
		r.createSubAgentToolExecutor(t.Context(), cfg, "exec-general", slog.Default())
		assert.True(t, wrapped, "memory wrapping should apply for non-native agents")
	})

	t.Run("agent with MCP servers and native tools gets memory wrapping", func(t *testing.T) {
		wrapped = false
		cfg := &agent.ResolvedAgentConfig{
			AgentName:  "HybridAgent",
			MCPServers: []string{"kubernetes-server"},
			LLMProvider: &config.LLMProviderConfig{
				NativeTools: map[config.GoogleNativeTool]bool{
					config.GoogleNativeToolGoogleSearch: true,
				},
			},
		}
		r.createSubAgentToolExecutor(t.Context(), cfg, "exec-hybrid", slog.Default())
		assert.True(t, wrapped, "memory wrapping should apply when MCP servers are present")
	})
}

// ─── FormatSubAgentResult ───────────────────────────────────────────────────

func TestFormatSubAgentResult_Completed(t *testing.T) {
	msg := FormatSubAgentResult(&SubAgentResult{
		ExecutionID: "exec-1",
		AgentName:   "LogAnalyzer",
		Status:      agent.ExecutionStatusCompleted,
		Result:      "Found 42 errors",
	})
	assert.Equal(t, agent.RoleUser, msg.Role)
	assert.Contains(t, msg.Content, "[Sub-agent completed]")
	assert.NotContains(t, msg.Content, "forced conclusion")
	assert.Contains(t, msg.Content, "LogAnalyzer")
	assert.Contains(t, msg.Content, "Found 42 errors")
}

func TestFormatSubAgentResult_CompletedWrapUp(t *testing.T) {
	msg := FormatSubAgentResult(&SubAgentResult{
		ExecutionID:  "exec-1",
		AgentName:    "LogAnalyzer",
		Status:       agent.ExecutionStatusCompleted,
		Result:       "Partial findings.",
		WrapUpReason: agent.WrapUpReasonTimeBudget,
	})
	assert.Equal(t, agent.RoleUser, msg.Role)
	assert.Contains(t, msg.Content, "[Sub-agent completed — forced conclusion (time budget)]")
	assert.Contains(t, msg.Content, "Partial findings.")
}

func TestFormatSubAgentResult_CompletedMaxIterations(t *testing.T) {
	msg := FormatSubAgentResult(&SubAgentResult{
		ExecutionID:  "exec-1",
		AgentName:    "LogAnalyzer",
		Status:       agent.ExecutionStatusCompleted,
		Result:       "Used all turns.",
		WrapUpReason: agent.WrapUpReasonMaxIterations,
	})
	assert.Contains(t, msg.Content, "[Sub-agent completed — forced conclusion (max iterations)]")
}

func TestFormatSubAgentResult_Failed(t *testing.T) {
	msg := FormatSubAgentResult(&SubAgentResult{
		ExecutionID: "exec-2",
		AgentName:   "Checker",
		Status:      agent.ExecutionStatusFailed,
		Error:       "connection refused",
	})
	assert.Equal(t, agent.RoleUser, msg.Role)
	assert.Contains(t, msg.Content, "[Sub-agent failed]")
	assert.Contains(t, msg.Content, "connection refused")
}

func TestFormatSubAgentResult_Cancelled(t *testing.T) {
	msg := FormatSubAgentResult(&SubAgentResult{
		ExecutionID: "exec-3",
		AgentName:   "LogAnalyzer",
		Status:      agent.ExecutionStatusCancelled,
		Error:       "Cancelled by SREOrchestrator: too slow",
	})
	assert.Equal(t, agent.RoleUser, msg.Role)
	assert.Equal(t,
		"[Sub-agent cancelled] LogAnalyzer (exec exec-3): Cancelled by SREOrchestrator: too slow",
		msg.Content,
	)
}

// ─── Test helpers ───────────────────────────────────────────────────────────

// newMinimalRunner creates a SubAgentRunner with a test registry (containing
// "TestAgent") and no DB deps. Suitable for channel mechanics and validation
// tests that don't call Dispatch.
func newMinimalRunner(maxConcurrent int) *SubAgentRunner {
	registry := config.BuildSubAgentRegistry(map[string]*config.AgentConfig{
		"TestAgent": {Description: "A test agent"},
	})
	return NewSubAgentRunner(
		context.Background(),
		&SubAgentDeps{},
		"parent-exec", "TestOrchestrator", "session-1", "stage-1",
		registry,
		&OrchestratorGuardrails{
			MaxConcurrentAgents: maxConcurrent,
			AgentTimeout:        5 * time.Minute,
		},
		nil,
	)
}

// TestSubAgentRunner_Dispatch_NeverSetsOrchestratorFields verifies the
// circularity prevention invariant: sub-agents dispatched by the orchestrator
// must have SubAgent set but must never receive SubAgentCatalog or
// SubAgentCollector, ensuring they cannot dispatch further sub-agents.
func TestSubAgentRunner_Dispatch_NeverSetsOrchestratorFields(t *testing.T) {
	ctx := context.Background()

	var captured atomic.Pointer[agent.ExecutionContext]
	runner, cleanup := setupIntegrationRunner(t,
		func(_ context.Context) (*agent.ExecutionResult, error) {
			return &agent.ExecutionResult{
				Status:        agent.ExecutionStatusCompleted,
				FinalAnalysis: "done",
			}, nil
		},
		func(execCtx *agent.ExecutionContext) {
			captured.Store(execCtx)
		},
	)
	defer cleanup()

	_, err := runner.Dispatch(ctx, "TestAgent", "verify no orchestrator wiring")
	require.NoError(t, err)

	_, err = runner.WaitForNext(ctx)
	require.NoError(t, err)

	execCtx := captured.Load()
	require.NotNil(t, execCtx, "controller should have captured the execution context")

	assert.NotNil(t, execCtx.SubAgent, "sub-agent context must be set")
	assert.Nil(t, execCtx.SubAgentCatalog, "sub-agents must not receive SubAgentCatalog")
	assert.Nil(t, execCtx.SubAgentCollector, "sub-agents must not receive SubAgentCollector")
}

// mockControllerFactory returns a factory that produces controllers
// calling resultFn when Run is invoked. resultFn receives ctx so tests
// can respect context cancellation/timeout.
type mockControllerFactory struct {
	resultFn func(ctx context.Context) (*agent.ExecutionResult, error)
}

func (f *mockControllerFactory) CreateController(_ config.AgentType, _ *agent.ExecutionContext) (agent.Controller, error) {
	return &mockController{resultFn: f.resultFn}, nil
}

type mockController struct {
	resultFn func(ctx context.Context) (*agent.ExecutionResult, error)
}

func (c *mockController) Run(ctx context.Context, _ *agent.ExecutionContext, _ string) (*agent.ExecutionResult, error) {
	return c.resultFn(ctx)
}

// capturingControllerFactory captures the ExecutionContext before delegating to the mock.
type capturingControllerFactory struct {
	resultFn  func(ctx context.Context) (*agent.ExecutionResult, error)
	captureFn func(execCtx *agent.ExecutionContext)
}

func (f *capturingControllerFactory) CreateController(_ config.AgentType, execCtx *agent.ExecutionContext) (agent.Controller, error) {
	if f.captureFn != nil {
		f.captureFn(execCtx)
	}
	return &mockController{resultFn: f.resultFn}, nil
}

// Compile-time check that noopEventPublisher satisfies agent.EventPublisher.
var _ agent.EventPublisher = noopEventPublisher{}
var _ agent.EventPublisher = &recordingEventPublisher{}

// noopEventPublisher satisfies agent.EventPublisher with no-ops.
type noopEventPublisher struct{}

func (noopEventPublisher) PublishTimelineCreated(_ context.Context, _ string, _ events.TimelineCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishTimelineCompleted(_ context.Context, _ string, _ events.TimelineCompletedPayload) error {
	return nil
}
func (noopEventPublisher) PublishStreamChunk(_ context.Context, _ string, _ events.StreamChunkPayload) error {
	return nil
}
func (noopEventPublisher) PublishSessionStatus(_ context.Context, _ string, _ events.SessionStatusPayload) error {
	return nil
}
func (noopEventPublisher) PublishStageStatus(_ context.Context, _ string, _ events.StageStatusPayload) error {
	return nil
}
func (noopEventPublisher) PublishChatCreated(_ context.Context, _ string, _ events.ChatCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishInteractionCreated(_ context.Context, _ string, _ events.InteractionCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishSessionProgress(_ context.Context, _ events.SessionProgressPayload) error {
	return nil
}
func (noopEventPublisher) PublishExecutionProgress(_ context.Context, _ string, _ events.ExecutionProgressPayload) error {
	return nil
}
func (noopEventPublisher) PublishExecutionStatus(_ context.Context, _ string, _ events.ExecutionStatusPayload) error {
	return nil
}

func (noopEventPublisher) PublishReviewStatus(_ context.Context, _ string, _ events.ReviewStatusPayload) error {
	return nil
}

func (noopEventPublisher) PublishSessionScoreUpdated(_ context.Context, _ string, _ events.SessionScoreUpdatedPayload) error {
	return nil
}

func (noopEventPublisher) PublishSessionPostInvestigationUpdated(_ context.Context, _ string, _ events.SessionPostInvestigationUpdatedPayload) error {
	return nil
}

// recordingEventPublisher embeds noopEventPublisher and records execution.status
// and timeline_event.created payloads for assertion.
type recordingEventPublisher struct {
	noopEventPublisher
	mu          sync.Mutex
	statEvs     []events.ExecutionStatusPayload
	timelineEvs []events.TimelineCreatedPayload
}

func (r *recordingEventPublisher) PublishExecutionStatus(_ context.Context, _ string, p events.ExecutionStatusPayload) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statEvs = append(r.statEvs, p)
	return nil
}

func (r *recordingEventPublisher) PublishTimelineCreated(_ context.Context, _ string, p events.TimelineCreatedPayload) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timelineEvs = append(r.timelineEvs, p)
	return nil
}

func (r *recordingEventPublisher) executionStatuses() []events.ExecutionStatusPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]events.ExecutionStatusPayload, len(r.statEvs))
	copy(cp, r.statEvs)
	return cp
}

func (r *recordingEventPublisher) timelineCreated() []events.TimelineCreatedPayload {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := make([]events.TimelineCreatedPayload, len(r.timelineEvs))
	copy(cp, r.timelineEvs)
	return cp
}

// setupIntegrationRunner creates a fully wired SubAgentRunner backed by
// testcontainers PostgreSQL. resultFn controls what the mock agent returns.
// An optional captureFn, if provided, is called with the ExecutionContext
// before each controller Run (useful for inspecting what was passed to sub-agents).
func setupIntegrationRunner(
	t *testing.T,
	resultFn func(ctx context.Context) (*agent.ExecutionResult, error),
	captureFn ...func(execCtx *agent.ExecutionContext),
) (*SubAgentRunner, func()) {
	t.Helper()

	dbClient := testdb.NewTestClient(t)
	ctx := context.Background()

	stageService := services.NewStageService(dbClient.Client)
	timelineService := services.NewTimelineService(dbClient.Client)
	messageService := services.NewMessageService(dbClient.Client)
	interactionService := services.NewInteractionService(dbClient.Client, messageService, nil)
	mcpRegistry := config.NewMCPServerRegistry(nil)
	sessionService := services.NewSessionService(
		dbClient.Client,
		config.NewChainRegistry(map[string]*config.ChainConfig{
			"test-chain": {
				AlertTypes: []string{"test"},
				Stages: []config.StageConfig{{
					Name:   "stage1",
					Agents: []config.StageAgentConfig{{Name: "TestAgent"}},
				}},
			},
		}),
		mcpRegistry,
	)

	session, err := sessionService.CreateSession(ctx, models.CreateSessionRequest{
		SessionID: uuid.New().String(),
		AlertData: "test alert",
		AgentType: "test",
		ChainID:   "test-chain",
	})
	require.NoError(t, err)

	// CreateSession creates an initial stage + execution. Query them with edges.
	stages, err := stageService.GetStagesBySession(ctx, session.ID, true)
	require.NoError(t, err)
	require.NotEmpty(t, stages)
	stageID := stages[0].ID

	// Use the pre-created execution as the parent orchestrator execution.
	executions, err := stageService.GetAgentExecutions(ctx, stageID)
	require.NoError(t, err)
	require.NotEmpty(t, executions)
	parentExecID := executions[0].ID

	testProvider := &config.LLMProviderConfig{
		Type:  config.LLMProviderTypeGoogle,
		Model: "test-model",
	}

	cfg := &config.Config{
		Defaults: &config.Defaults{LLMProvider: "test-provider"},
		AgentRegistry: config.NewAgentRegistry(map[string]*config.AgentConfig{
			"TestAgent": {Description: "A test agent"},
		}),
		LLMProviderRegistry: config.NewLLMProviderRegistry(map[string]*config.LLMProviderConfig{
			"test-provider": testProvider,
		}),
		MCPServerRegistry: config.NewMCPServerRegistry(nil),
	}

	chain := &config.ChainConfig{
		AlertTypes: []string{"test"},
		Stages: []config.StageConfig{{
			Name:   "stage1",
			Agents: []config.StageAgentConfig{{Name: "TestAgent"}},
		}},
	}

	var factory agent.ControllerFactory
	if len(captureFn) > 0 && captureFn[0] != nil {
		factory = &capturingControllerFactory{resultFn: resultFn, captureFn: captureFn[0]}
	} else {
		factory = &mockControllerFactory{resultFn: resultFn}
	}
	agentFactory := agent.NewAgentFactory(factory)

	registry := config.BuildSubAgentRegistry(cfg.AgentRegistry.GetAll())

	deps := &SubAgentDeps{
		Config:             cfg,
		Chain:              chain,
		AgentFactory:       agentFactory,
		MCPFactory:         nil, // sub-agents get stub executor
		LLMClient:          nil, // controller is mocked, LLM not called
		EventPublisher:     nil,
		PromptBuilder:      nil,
		StageService:       stageService,
		TimelineService:    timelineService,
		MessageService:     messageService,
		InteractionService: interactionService,
		AlertData:          "test alert",
		AlertType:          "test",
	}

	runner := NewSubAgentRunner(
		context.Background(),
		deps,
		parentExecID,
		"TestOrchestrator",
		session.ID,
		stageID,
		registry,
		&OrchestratorGuardrails{
			MaxConcurrentAgents: 5,
			AgentTimeout:        30 * time.Second,
		},
		nil,
	)

	return runner, func() {}
}
