package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/codeready-toolchain/tarsy/ent/llminteraction"
	"github.com/codeready-toolchain/tarsy/ent/message"
	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// incidentFieldSet has one unconditional field and one gated on "action".
func incidentFieldSet() *config.FieldSet {
	return &config.FieldSet{
		Instructions: "Values must come from tool output.",
		Fields: []config.FieldSpec{
			{Name: "hosts", Description: "Affected hosts.", Pattern: `[a-z0-9.-]+`},
			{Name: "services", Description: "Causing services.", RequiredLabels: []string{"action"}},
		},
	}
}

func textResponse(text string, total int) mockLLMResponse {
	return mockLLMResponse{chunks: []agent.Chunk{
		&agent.TextChunk{Content: text},
		&agent.UsageChunk{InputTokens: total - 10, OutputTokens: 10, TotalTokens: total},
	}}
}

func fieldParseFailures(chain string) float64 {
	return testutil.ToFloat64(metrics.SessionFieldsParseFailuresTotal.WithLabelValues(chain))
}

func fieldExtractionInteractions(t *testing.T, execCtx *agent.ExecutionContext) []string {
	t.Helper()
	list, err := execCtx.Services.Interaction.GetLLMInteractionsList(t.Context(), execCtx.SessionID)
	require.NoError(t, err)
	var ids []string
	for _, i := range list {
		if i.InteractionType == llminteraction.InteractionTypeFieldExtraction {
			ids = append(ids, i.ID)
		}
	}
	return ids
}

func TestExecSummaryController_FieldExtraction(t *testing.T) {
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			textResponse("Checkout and payments overloaded node-17.\nLABELS: action", 100),
			textResponse("```json\n{\"hosts\": [\"node-17.example\"], \"services\": [\"checkout\", \"payments\"]}\n```", 50),
		},
	}
	execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
	execCtx.EventPublisher = &noopEventPublisher{}
	execCtx.ChainID = "test-chain"
	nativeTools := map[config.GoogleNativeTool]bool{config.GoogleNativeToolGoogleSearch: true}
	execCtx.Config.LLMProvider = &config.LLMProviderConfig{Model: "test-model", NativeTools: nativeTools}
	ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), incidentFieldSet())

	before := fieldParseFailures("test-chain")
	analysis := "Root cause: checkout and payments saturated node-17.example."
	result, err := ctrl.Run(t.Context(), execCtx, analysis)
	require.NoError(t, err)

	assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)
	assert.Equal(t, "Checkout and payments overloaded node-17.", result.FinalAnalysis)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"action"}, *result.Labels)
	assert.Equal(t, map[string][]string{
		"hosts":    {"node-17.example"},
		"services": {"checkout", "payments"},
	}, result.Fields)
	assert.Equal(t, 150, result.TokensUsed.TotalTokens, "extraction tokens count toward the execution")
	assert.Equal(t, before, fieldParseFailures("test-chain"))

	// The extraction is a fresh conversation: system + user, no summary turns.
	require.Len(t, llm.capturedInputs, 2)
	msgs := llm.capturedInputs[1].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, agent.RoleSystem, msgs[0].Role)
	assert.Equal(t, execCtx.PromptBuilder.BuildFieldExtractionSystemPrompt(), msgs[0].Content)
	assert.Equal(t, agent.RoleUser, msgs[1].Role)
	assert.Contains(t, msgs[1].Content, analysis)
	assert.Contains(t, msgs[1].Content, "Test alert: CPU high on prod-server-1")
	assert.Contains(t, msgs[1].Content, "Session labels: action")
	assert.Contains(t, msgs[1].Content, "- services: Causing services.")
	assert.Nil(t, llm.capturedInputs[1].Tools)

	// Native tools stay on for the summary but are off for the copy-only
	// extraction, without touching the stage's provider config.
	assert.Equal(t, nativeTools, llm.capturedInputs[0].Config.NativeTools)
	assert.Nil(t, llm.capturedInputs[1].Config.NativeTools)
	assert.Equal(t, "test-model", llm.capturedInputs[1].Config.Model)
	assert.Equal(t, nativeTools, execCtx.Config.LLMProvider.NativeTools)

	// The first extraction call drops the provider's replay cache of the summary turns.
	assert.False(t, llm.capturedInputs[0].ClearCache)
	assert.True(t, llm.capturedInputs[1].ClearCache)

	// Audited as its own LLM interaction whose conversation is only the extraction.
	ids := fieldExtractionInteractions(t, execCtx)
	require.Len(t, ids, 1)
	conv, err := execCtx.Services.Interaction.ReconstructConversation(t.Context(), ids[0])
	require.NoError(t, err)
	require.Len(t, conv, 3)
	assert.Equal(t, message.RoleSystem, conv[0].Role)
	assert.Equal(t, execCtx.PromptBuilder.BuildFieldExtractionSystemPrompt(), conv[0].Content)
	assert.Equal(t, message.RoleAssistant, conv[2].Role)

	// The extraction JSON does not become a timeline response of the stage.
	events, err := execCtx.Services.Timeline.GetAgentTimeline(t.Context(), execCtx.ExecutionID)
	require.NoError(t, err)
	for _, ev := range events {
		assert.NotContains(t, ev.Content, `"hosts"`, "event %s must not carry extraction output", ev.EventType)
		if ev.EventType == timelineevent.EventTypeFinalAnalysis {
			assert.Equal(t, "Checkout and payments overloaded node-17.", ev.Content)
		}
	}
}

func TestExecSummaryController_FieldExtractionSkippedWhenNoFieldApplies(t *testing.T) {
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			textResponse("Pod recovered after restart.\nLABELS: noise", 100),
		},
	}
	execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
	set := &config.FieldSet{Fields: []config.FieldSpec{
		{Name: "services", Description: "Causing services.", RequiredLabels: []string{"action"}},
	}}
	ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), set)

	result, err := ctrl.Run(t.Context(), execCtx, "analysis")
	require.NoError(t, err)
	assert.Equal(t, 1, llm.callCount, "no extraction call when no field applies")
	require.NotNil(t, result.Fields)
	assert.Empty(t, result.Fields)
	require.NotNil(t, result.Labels)
	assert.Equal(t, []string{"noise"}, *result.Labels)
	assert.Empty(t, fieldExtractionInteractions(t, execCtx))
}

func TestExecSummaryController_FieldExtractionOffersOnlyApplicableFields(t *testing.T) {
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			textResponse("Pod recovered after restart.", 100),
			// services does not apply without the action label.
			textResponse(`{"hosts": ["web-1"], "services": ["checkout"]}`, 50),
			textResponse(`{"hosts": ["web-1"]}`, 50),
		},
	}
	execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
	ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), incidentFieldSet())

	result, err := ctrl.Run(t.Context(), execCtx, "analysis")
	require.NoError(t, err)
	require.NotNil(t, result.Labels)
	assert.Empty(t, *result.Labels)
	assert.Equal(t, map[string][]string{"hosts": {"web-1"}}, result.Fields)

	require.Len(t, llm.capturedInputs, 3)
	user := llm.capturedInputs[1].Messages[1].Content
	assert.Contains(t, user, "- hosts: Affected hosts.")
	assert.NotContains(t, user, "- services:")
	assert.NotContains(t, user, "Session labels:", "no labels line when the session has no labels")
	reminder := llm.capturedInputs[2].Messages[3].Content
	assert.Contains(t, reminder, `unknown field "services"; allowed: hosts`)
}

func TestExecSummaryController_FieldExtractionReminderSuccess(t *testing.T) {
	llm := &mockLLMClient{
		capture: true,
		responses: []mockLLMResponse{
			textResponse("Summary.\nLABELS: action", 100),
			textResponse(`Here you go: {"hosts": ["web-1"]}`, 50),
			textResponse(`{"hosts": ["web-1"], "services": ["checkout"]}`, 50),
		},
	}
	execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
	execCtx.ChainID = "reminder-success-chain"
	ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), incidentFieldSet())

	result, err := ctrl.Run(t.Context(), execCtx, "analysis")
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"hosts": {"web-1"}, "services": {"checkout"}}, result.Fields)
	assert.Equal(t, 200, result.TokensUsed.TotalTokens)
	assert.Equal(t, float64(0), fieldParseFailures("reminder-success-chain"))

	require.Len(t, llm.capturedInputs, 3)
	msgs := llm.capturedInputs[2].Messages
	require.Len(t, msgs, 4, "reminder continues the extraction conversation")
	assert.True(t, llm.capturedInputs[1].ClearCache, "first extraction call clears the summary turns")
	assert.False(t, llm.capturedInputs[2].ClearCache, "reminder keeps the cached extraction response")
	assert.Equal(t, agent.RoleAssistant, msgs[2].Role)
	assert.Equal(t, `Here you go: {"hosts": ["web-1"]}`, msgs[2].Content)
	assert.Equal(t, execCtx.PromptBuilder.BuildFieldExtractionReminderPrompt(
		"the response is not a JSON object", incidentFieldSet().Fields), msgs[3].Content)
	assert.Len(t, fieldExtractionInteractions(t, execCtx), 2)
}

func TestExecSummaryController_FieldExtractionFailOpen(t *testing.T) {
	tests := []struct {
		name          string
		extraction    []mockLLMResponse
		wantCalls     int
		wantMetricInc float64
	}{
		{
			name: "still invalid after reminder",
			extraction: []mockLLMResponse{
				textResponse(`{"hosts": ["Bad Host"]}`, 50),
				textResponse(`{"hosts": ["Still Bad"]}`, 50),
			},
			wantCalls:     3,
			wantMetricInc: 1,
		},
		{
			name: "reminder LLM call errors",
			extraction: []mockLLMResponse{
				textResponse(`not json`, 50),
				{err: fmt.Errorf("provider down")},
			},
			wantCalls:     3,
			wantMetricInc: 1,
		},
		{
			name: "first extraction LLM call errors",
			extraction: []mockLLMResponse{
				{err: fmt.Errorf("provider down")},
			},
			wantCalls:     2,
			wantMetricInc: 0,
		},
		{
			name: "empty response then empty reminder",
			extraction: []mockLLMResponse{
				textResponse("  ", 50),
				textResponse("", 50),
			},
			wantCalls:     3,
			wantMetricInc: 1,
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			responses := append([]mockLLMResponse{textResponse("Summary.\nLABELS: action", 100)}, tt.extraction...)
			llm := &mockLLMClient{responses: responses}
			execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
			execCtx.ChainID = fmt.Sprintf("fail-open-chain-%d", i)
			ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), incidentFieldSet())

			before := fieldParseFailures(execCtx.ChainID)
			result, err := ctrl.Run(t.Context(), execCtx, "analysis")
			require.NoError(t, err)
			assert.Equal(t, agent.ExecutionStatusCompleted, result.Status)
			assert.Equal(t, "Summary.", result.FinalAnalysis)
			require.NotNil(t, result.Labels, "a field failure never costs the session its labels")
			assert.Equal(t, []string{"action"}, *result.Labels)
			assert.Nil(t, result.Fields)
			assert.Equal(t, tt.wantCalls, llm.callCount)
			assert.Equal(t, before+tt.wantMetricInc, fieldParseFailures(execCtx.ChainID))
		})
	}
}

func TestExecSummaryController_FieldExtractionRunsWhenSummaryFails(t *testing.T) {
	t.Run("unconditional fields are extracted", func(t *testing.T) {
		llm := &mockLLMClient{
			capture: true,
			responses: []mockLLMResponse{
				{chunks: []agent.Chunk{&agent.ErrorChunk{Message: "summary model failed", Code: "max_retries", Retryable: false}}},
				textResponse(`{"hosts": ["web-1"]}`, 50),
			},
		}
		execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
		ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), incidentFieldSet())

		result, err := ctrl.Run(t.Context(), execCtx, "Root cause on web-1.")
		require.NoError(t, err, "summary failure is reported in the result so fields survive")
		assert.Equal(t, agent.ExecutionStatusFailed, result.Status)
		require.Error(t, result.Error)
		assert.Contains(t, result.Error.Error(), "executive_summary LLM call failed")
		assert.Nil(t, result.Labels)
		assert.Equal(t, map[string][]string{"hosts": {"web-1"}}, result.Fields)
		require.Len(t, llm.capturedInputs, 2)
		assert.True(t, strings.Contains(llm.capturedInputs[1].Messages[1].Content, "Root cause on web-1."))
	})

	t.Run("label-gated fields do not apply", func(t *testing.T) {
		llm := &mockLLMClient{
			responses: []mockLLMResponse{
				{chunks: []agent.Chunk{&agent.ErrorChunk{Message: "summary model failed", Code: "max_retries", Retryable: false}}},
			},
		}
		execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
		set := &config.FieldSet{Fields: []config.FieldSpec{
			{Name: "services", Description: "Causing services.", RequiredLabels: []string{"action"}},
		}}
		ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), set)

		result, err := ctrl.Run(t.Context(), execCtx, "analysis")
		require.NoError(t, err)
		assert.Equal(t, agent.ExecutionStatusFailed, result.Status)
		assert.Equal(t, 1, llm.callCount)
		require.NotNil(t, result.Fields)
		assert.Empty(t, result.Fields)
	})
}

func TestExecSummaryController_NoFieldSetMakesNoExtraCall(t *testing.T) {
	llm := &mockLLMClient{
		responses: []mockLLMResponse{
			textResponse("Summary.\nLABELS: action", 100),
		},
	}
	execCtx := newTestExecCtx(t, llm, &mockToolExecutor{})
	ctrl := NewExecSummaryController(execCtx.PromptBuilder, config.BuiltinLabelMap(), nil)

	result, err := ctrl.Run(t.Context(), execCtx, "analysis")
	require.NoError(t, err)
	assert.Equal(t, 1, llm.callCount)
	assert.Nil(t, result.Fields)
}
