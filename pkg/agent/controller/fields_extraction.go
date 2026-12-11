package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/codeready-toolchain/tarsy/ent/llminteraction"
	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/pkg/config"
	"github.com/codeready-toolchain/tarsy/pkg/metrics"
)

// runFieldExtraction runs session field extraction after the exec-summary call
// and attaches the result. It runs even when the summary call failed (its input
// is the final analysis, not the summary); then labels are unknown and only
// fields without required_labels apply. It never changes the summary outcome,
// and it is skipped once the context is cancelled or timed out.
func (c *SingleShotController) runFieldExtraction(
	ctx context.Context,
	execCtx *agent.ExecutionContext,
	finalAnalysis string,
	fbState *FallbackState,
	result *agent.ExecutionResult,
	runErr error,
) (*agent.ExecutionResult, error) {
	if ctx.Err() != nil {
		return result, runErr
	}
	var labels []string
	if runErr == nil {
		if result == nil || result.Status == agent.ExecutionStatusCancelled || result.Status == agent.ExecutionStatusTimedOut {
			return result, runErr
		}
		if result.Labels != nil {
			labels = *result.Labels
		}
	}

	fields, usage := extractSessionFields(ctx, execCtx, fbState, *c.cfg.FieldSet, finalAnalysis, labels)

	if runErr != nil {
		return &agent.ExecutionResult{
			Status:     agent.StatusFromErr(runErr),
			Error:      runErr,
			TokensUsed: usage,
			Fields:     fields,
		}, nil
	}
	accumulateTokenUsage(&result.TokensUsed, &usage)
	result.Fields = fields
	return result, nil
}

// extractSessionFields picks the fields that apply to the session's labels and,
// when at least one does, runs one Generate on a fresh conversation with no
// tools plus at most one reminder. Returns an empty map when no field applies
// (no LLM call) and nil when extraction failed.
func extractSessionFields(
	ctx context.Context,
	execCtx *agent.ExecutionContext,
	fbState *FallbackState,
	set config.FieldSet,
	finalAnalysis string,
	labels []string,
) (map[string][]string, agent.TokenUsage) {
	var usage agent.TokenUsage
	fields := set.ApplicableFields(labels)
	if len(fields) == 0 {
		return map[string][]string{}, usage
	}
	logger := slog.With("session_id", execCtx.SessionID, "execution_id", execCtx.ExecutionID, "chain_id", execCtx.ChainID)

	eventSeq, err := execCtx.Services.Timeline.GetMaxSequenceForExecution(ctx, execCtx.ExecutionID)
	if err != nil {
		logger.Warn("Failed to get max event sequence for field extraction, starting from 0", "error", err)
	}
	msgSeq, err := execCtx.Services.Message.GetMaxSequenceForExecution(ctx, execCtx.ExecutionID)
	if err != nil {
		logger.Warn("Failed to get max message sequence for field extraction, starting from 0", "error", err)
	}

	pb := execCtx.PromptBuilder
	messages := []agent.ConversationMessage{
		{Role: agent.RoleSystem, Content: pb.BuildFieldExtractionSystemPrompt()},
		{Role: agent.RoleUser, Content: pb.BuildFieldExtractionUserPrompt(finalAnalysis, execCtx.AlertData, labels, set, fields)},
	}
	if err := storeMessages(ctx, execCtx, messages, &msgSeq); err != nil {
		logger.Warn("Session field extraction skipped: failed to store messages (fail-open)", "error", err)
		return nil, usage
	}

	resp, err := generateFieldExtraction(ctx, execCtx, fbState, messages, &msgSeq, &eventSeq, 1)
	if err != nil {
		logger.Warn("Session field extraction LLM call failed (fail-open)", "error", err)
		return nil, usage
	}
	accumulateUsage(&usage, resp)

	parsed, parseErr := ParseFields(resp.Text, fields)
	if parseErr == nil {
		return parsed, usage
	}

	reminder := pb.BuildFieldExtractionReminderPrompt(parseErr.Error(), fields)
	messages = append(messages,
		agent.ConversationMessage{Role: agent.RoleAssistant, Content: resp.Text},
		agent.ConversationMessage{Role: agent.RoleUser, Content: reminder},
	)
	storeObservationMessage(ctx, execCtx, reminder, &msgSeq)

	resp, err = generateFieldExtraction(ctx, execCtx, fbState, messages, &msgSeq, &eventSeq, 2)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("Session field extraction reminder LLM call failed (fail-open)",
				"first_error", parseErr.Error(), "error", err)
			metrics.SessionFieldsParseFailuresTotal.WithLabelValues(execCtx.ChainID).Inc()
		}
		return nil, usage
	}
	accumulateUsage(&usage, resp)

	parsed, err = ParseFields(resp.Text, fields)
	if err != nil {
		logger.Warn("Session fields still invalid after reminder (fail-open)",
			"first_error", parseErr.Error(), "error", err)
		metrics.SessionFieldsParseFailuresTotal.WithLabelValues(execCtx.ChainID).Inc()
		return nil, usage
	}
	return parsed, usage
}

// generateFieldExtraction makes one extraction Generate (with provider
// fallback), stores the assistant message and records the LLM interaction.
// Text is not streamed into the timeline: the extraction is audited through
// its LLM interaction, and its JSON must not show up as the stage's response.
func generateFieldExtraction(
	ctx context.Context,
	execCtx *agent.ExecutionContext,
	fbState *FallbackState,
	messages []agent.ConversationMessage,
	msgSeq *int,
	eventSeq *int,
	iteration int,
) (*LLMResponse, error) {
	startTime := time.Now()
	var streamed *StreamedResponse
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		llmStart := time.Now()
		// The provider's replay cache for this execution holds the summary
		// turns. Clear it on the first extraction call so the reminder replays
		// the extraction response, not the summary.
		clearCache := fbState.consumeClearCache() || iteration == 1
		var err error
		streamed, err = callLLMWithoutTimeline(ctx, execCtx, &agent.GenerateInput{
			SessionID:   execCtx.SessionID,
			ExecutionID: execCtx.ExecutionID,
			Messages:    messages,
			// Copy-only step: no native tools (search, URL context, code execution).
			Config:     agent.CloneProviderWithoutNativeTools(execCtx.Config.LLMProvider),
			Tools:      nil,
			Backend:    execCtx.Config.LLMBackend,
			ClearCache: clearCache,
		})
		metrics.ObserveLLMCall(execCtx.Config.LLMProviderName, execCtx.Config.LLMProvider.Model,
			time.Since(llmStart), metricsTokens(streamed, err), err)
		if err == nil {
			break
		}
		if !tryFallback(ctx, execCtx, fbState, err, eventSeq) {
			return nil, err
		}
		startTime = time.Now()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	resp := streamed.LLMResponse
	assistantMsg, err := storeAssistantMessage(ctx, execCtx, resp, msgSeq)
	if err != nil {
		return nil, fmt.Errorf("failed to store field extraction response: %w", err)
	}
	recordLLMInteraction(ctx, execCtx, iteration, llminteraction.InteractionTypeFieldExtraction, len(messages), resp, &assistantMsg.ID, startTime)
	return resp, nil
}

// callLLMWithoutTimeline is callLLMWithStreaming without streaming timeline
// events or WebSocket chunks. The initial-response and stall timeouts still apply.
func callLLMWithoutTimeline(ctx context.Context, execCtx *agent.ExecutionContext, input *agent.GenerateInput) (*StreamedResponse, error) {
	llmCtx, llmCancel := context.WithCancel(ctx)
	defer llmCancel()

	grpcInput := *input
	grpcInput.PromptCache = input.PromptCache && promptCachingEnabled(execCtx)
	stream, err := execCtx.LLMClient.Generate(llmCtx, &grpcInput)
	if err != nil {
		return nil, fmt.Errorf("LLM Generate failed: %w", err)
	}
	resp, err := collectStreamWithCallback(stream, nil, llmCancel,
		execCtx.Config.InitialResponseTimeout, execCtx.Config.StallTimeout)
	if err != nil {
		return nil, err
	}
	return &StreamedResponse{LLMResponse: resp}, nil
}
