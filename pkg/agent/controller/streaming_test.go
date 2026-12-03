package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/codeready-toolchain/tarsy/ent/timelineevent"
	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/pkg/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ============================================================================
// collectStream tests
// ============================================================================

func TestCollectStream(t *testing.T) {
	t.Run("text chunks concatenated", func(t *testing.T) {
		ch := make(chan agent.Chunk, 3)
		ch <- &agent.TextChunk{Content: "Hello "}
		ch <- &agent.TextChunk{Content: "world"}
		ch <- &agent.TextChunk{Content: "!"}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		assert.Equal(t, "Hello world!", resp.Text)
	})

	t.Run("thinking chunks concatenated", func(t *testing.T) {
		ch := make(chan agent.Chunk, 2)
		ch <- &agent.ThinkingChunk{Content: "Let me think "}
		ch <- &agent.ThinkingChunk{Content: "about this."}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		assert.Equal(t, "Let me think about this.", resp.ThinkingText)
	})

	t.Run("tool call chunks collected", func(t *testing.T) {
		ch := make(chan agent.Chunk, 2)
		ch <- &agent.ToolCallChunk{CallID: "c1", Name: "k8s.pods", Arguments: "{}"}
		ch <- &agent.ToolCallChunk{CallID: "c2", Name: "k8s.logs", Arguments: "{\"pod\": \"web\"}"}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		require.Len(t, resp.ToolCalls, 2)
		assert.Equal(t, "c1", resp.ToolCalls[0].ID)
		assert.Equal(t, "k8s.pods", resp.ToolCalls[0].Name)
		assert.Equal(t, "c2", resp.ToolCalls[1].ID)
	})

	t.Run("usage chunk captured", func(t *testing.T) {
		ch := make(chan agent.Chunk, 1)
		ch <- &agent.UsageChunk{InputTokens: 10, OutputTokens: 20, TotalTokens: 30, ThinkingTokens: 5}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		assert.Equal(t, 10, resp.Usage.InputTokens)
		assert.Equal(t, 20, resp.Usage.OutputTokens)
		assert.Equal(t, 30, resp.Usage.TotalTokens)
		assert.Equal(t, 5, resp.Usage.ThinkingTokens)
	})

	t.Run("last usage chunk wins including cache fields", func(t *testing.T) {
		ch := make(chan agent.Chunk, 2)
		ch <- &agent.UsageChunk{InputTokens: 10, OutputTokens: 1, TotalTokens: 11, CacheReadTokens: 8, CacheCreationTokens: 2}
		ch <- &agent.UsageChunk{InputTokens: 20, OutputTokens: 5, TotalTokens: 25, CacheReadTokens: 15, CacheCreationTokens: 3}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		require.NotNil(t, resp.Usage)
		assert.Equal(t, 20, resp.Usage.InputTokens)
		assert.Equal(t, 5, resp.Usage.OutputTokens)
		assert.Equal(t, 25, resp.Usage.TotalTokens)
		assert.Equal(t, 15, resp.Usage.CacheReadTokens)
		assert.Equal(t, 3, resp.Usage.CacheCreationTokens)
	})

	t.Run("code execution chunks collected", func(t *testing.T) {
		ch := make(chan agent.Chunk, 1)
		ch <- &agent.CodeExecutionChunk{Code: "print('hi')", Result: "hi"}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		require.Len(t, resp.CodeExecutions, 1)
		assert.Equal(t, "print('hi')", resp.CodeExecutions[0].Code)
		assert.Equal(t, "hi", resp.CodeExecutions[0].Result)
	})

	t.Run("grounding chunks collected", func(t *testing.T) {
		ch := make(chan agent.Chunk, 2)
		ch <- &agent.GroundingChunk{
			WebSearchQueries: []string{"query1"},
			Sources: []agent.GroundingSource{
				{URI: "https://example.com", Title: "Example"},
			},
		}
		ch <- &agent.GroundingChunk{
			Sources: []agent.GroundingSource{
				{URI: "https://docs.k8s.io", Title: "K8s Docs"},
			},
		}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		require.Len(t, resp.Groundings, 2)
		assert.Equal(t, []string{"query1"}, resp.Groundings[0].WebSearchQueries)
		assert.Equal(t, "https://example.com", resp.Groundings[0].Sources[0].URI)
		assert.Empty(t, resp.Groundings[1].WebSearchQueries)
		assert.Equal(t, "https://docs.k8s.io", resp.Groundings[1].Sources[0].URI)
	})

	t.Run("empty stream has no groundings", func(t *testing.T) {
		ch := make(chan agent.Chunk, 1)
		ch <- &agent.TextChunk{Content: "hello"}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		assert.Nil(t, resp.Groundings)
	})

	t.Run("error chunk returns error with partial output", func(t *testing.T) {
		ch := make(chan agent.Chunk, 2)
		ch <- &agent.TextChunk{Content: "partial"}
		ch <- &agent.ErrorChunk{Message: "rate limited", Code: "429", Retryable: true}
		close(ch)

		resp, err := collectStream(ch)
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.Contains(t, err.Error(), "rate limited")
		assert.Contains(t, err.Error(), "429")
		assert.Contains(t, err.Error(), "retryable: true")

		var poe *PartialOutputError
		require.ErrorAs(t, err, &poe)
		assert.Equal(t, "partial", poe.PartialText)
	})

	t.Run("empty stream returns empty response", func(t *testing.T) {
		ch := make(chan agent.Chunk)
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		assert.Empty(t, resp.Text)
		assert.Empty(t, resp.ThinkingText)
		assert.Empty(t, resp.ToolCalls)
		assert.Nil(t, resp.Usage)
	})

	t.Run("mixed chunks collected correctly", func(t *testing.T) {
		ch := make(chan agent.Chunk, 6)
		ch <- &agent.ThinkingChunk{Content: "Thinking..."}
		ch <- &agent.TextChunk{Content: "I'll check pods."}
		ch <- &agent.ToolCallChunk{CallID: "c1", Name: "k8s.pods", Arguments: "{}"}
		ch <- &agent.UsageChunk{InputTokens: 50, OutputTokens: 100, TotalTokens: 150}
		close(ch)

		resp, err := collectStream(ch)
		require.NoError(t, err)
		assert.Equal(t, "Thinking...", resp.ThinkingText)
		assert.Equal(t, "I'll check pods.", resp.Text)
		require.Len(t, resp.ToolCalls, 1)
		require.NotNil(t, resp.Usage)
		assert.Equal(t, 150, resp.Usage.TotalTokens)
	})
}

// ============================================================================
// callLLM tests
// ============================================================================

func TestCallLLM(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		llm := &mockLLMClient{
			responses: []mockLLMResponse{
				{chunks: []agent.Chunk{
					&agent.TextChunk{Content: "Hello"},
					&agent.UsageChunk{InputTokens: 5, OutputTokens: 10, TotalTokens: 15},
				}},
			},
		}

		resp, err := callLLM(context.Background(), llm, &agent.GenerateInput{})
		require.NoError(t, err)
		assert.Equal(t, "Hello", resp.Text)
		assert.Equal(t, 15, resp.Usage.TotalTokens)
	})

	t.Run("generate error", func(t *testing.T) {
		llm := &mockLLMClient{
			responses: []mockLLMResponse{
				{err: fmt.Errorf("connection refused")},
			},
		}

		resp, err := callLLM(context.Background(), llm, &agent.GenerateInput{})
		require.Error(t, err)
		assert.Nil(t, resp)
		assert.Contains(t, err.Error(), "LLM Generate failed")
	})
}

// ============================================================================
// collectStreamWithCallback tests
// ============================================================================

func TestCollectStreamWithCallback_NilCallback(t *testing.T) {
	// nil callback should behave like collectStream
	ch := make(chan agent.Chunk, 3)
	ch <- &agent.TextChunk{Content: "Hello "}
	ch <- &agent.TextChunk{Content: "world"}
	ch <- &agent.UsageChunk{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	close(ch)

	resp, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Hello world", resp.Text)
	assert.Equal(t, 15, resp.Usage.TotalTokens)
}

func TestCollectStreamWithCallback_TextCallback(t *testing.T) {
	var callbacks []struct {
		chunkType string
		delta     string
	}

	callback := func(chunkType string, delta string) {
		callbacks = append(callbacks, struct {
			chunkType string
			delta     string
		}{chunkType, delta})
	}

	ch := make(chan agent.Chunk, 3)
	ch <- &agent.TextChunk{Content: "Hello "}
	ch <- &agent.TextChunk{Content: "world"}
	ch <- &agent.UsageChunk{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	close(ch)

	resp, err := collectStreamWithCallback(ch, callback, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Hello world", resp.Text)

	// Should have 2 text callbacks with delta content (not accumulated)
	require.Len(t, callbacks, 2)
	assert.Equal(t, ChunkTypeText, callbacks[0].chunkType)
	assert.Equal(t, "Hello ", callbacks[0].delta) // First delta
	assert.Equal(t, ChunkTypeText, callbacks[1].chunkType)
	assert.Equal(t, "world", callbacks[1].delta) // Second delta (not accumulated)
}

func TestCollectStreamWithCallback_ThinkingAndTextCallbacks(t *testing.T) {
	var callbacks []struct {
		chunkType string
		delta     string
	}

	callback := func(chunkType string, delta string) {
		callbacks = append(callbacks, struct {
			chunkType string
			delta     string
		}{chunkType, delta})
	}

	ch := make(chan agent.Chunk, 4)
	ch <- &agent.ThinkingChunk{Content: "Let me "}
	ch <- &agent.ThinkingChunk{Content: "think..."}
	ch <- &agent.TextChunk{Content: "The answer is 42."}
	close(ch)

	resp, err := collectStreamWithCallback(ch, callback, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "The answer is 42.", resp.Text)
	assert.Equal(t, "Let me think...", resp.ThinkingText)

	// 2 thinking deltas + 1 text delta
	require.Len(t, callbacks, 3)
	assert.Equal(t, ChunkTypeThinking, callbacks[0].chunkType)
	assert.Equal(t, "Let me ", callbacks[0].delta)
	assert.Equal(t, ChunkTypeThinking, callbacks[1].chunkType)
	assert.Equal(t, "think...", callbacks[1].delta) // Delta, not accumulated
	assert.Equal(t, ChunkTypeText, callbacks[2].chunkType)
	assert.Equal(t, "The answer is 42.", callbacks[2].delta)
}

func TestCollectStreamWithCallback_ErrorChunk(t *testing.T) {
	ch := make(chan agent.Chunk, 3)
	ch <- &agent.TextChunk{Content: "partial "}
	ch <- &agent.ErrorChunk{Message: "rate limit exceeded", Code: "429", Retryable: true}
	close(ch)

	callbackCount := 0
	callback := func(chunkType string, content string) {
		callbackCount++
	}

	_, err := collectStreamWithCallback(ch, callback, nil, 0, 0)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "rate limit exceeded")
	assert.Equal(t, 1, callbackCount) // Only the first text chunk callback fired

	// Should be a PartialOutputError with partial text and error code preserved
	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, "partial ", poe.PartialText)
	assert.False(t, poe.IsLoop)
	assert.Equal(t, LLMErrorCode("429"), poe.Code)
	assert.True(t, poe.Retryable)
}

func TestCollectStreamWithCallback_ToolCalls(t *testing.T) {
	ch := make(chan agent.Chunk, 3)
	ch <- &agent.TextChunk{Content: "Let me check that."}
	ch <- &agent.ToolCallChunk{CallID: "tc-1", Name: "get_pods", Arguments: `{"namespace":"default"}`}
	close(ch)

	resp, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Let me check that.", resp.Text)
	require.Len(t, resp.ToolCalls, 1)
	assert.Equal(t, "get_pods", resp.ToolCalls[0].Name)
}

func TestCollectStreamWithCallback_EmptyStream(t *testing.T) {
	ch := make(chan agent.Chunk)
	close(ch) // Immediately closed — no chunks

	resp, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "", resp.Text)
	assert.Equal(t, "", resp.ThinkingText)
	assert.Nil(t, resp.ToolCalls)
	assert.Nil(t, resp.Usage)
	assert.Nil(t, resp.Groundings)
	assert.Nil(t, resp.CodeExecutions)
}

func TestCollectStreamWithCallback_GroundingChunks(t *testing.T) {
	ch := make(chan agent.Chunk, 2)
	ch <- &agent.GroundingChunk{
		Sources: []agent.GroundingSource{
			{URI: "https://example.com", Title: "Example"},
		},
		WebSearchQueries: []string{"test query"},
	}
	ch <- &agent.TextChunk{Content: "Based on search results..."}
	close(ch)

	resp, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Based on search results...", resp.Text)
	require.Len(t, resp.Groundings, 1)
	assert.Equal(t, "https://example.com", resp.Groundings[0].Sources[0].URI)
	assert.Equal(t, []string{"test query"}, resp.Groundings[0].WebSearchQueries)
}

func TestCollectStreamWithCallback_CodeExecutionChunks(t *testing.T) {
	ch := make(chan agent.Chunk, 3)
	ch <- &agent.CodeExecutionChunk{Code: "print('hello')", Result: ""}
	ch <- &agent.CodeExecutionChunk{Code: "", Result: "hello"}
	ch <- &agent.TextChunk{Content: "Executed successfully."}
	close(ch)

	resp, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Executed successfully.", resp.Text)
	require.Len(t, resp.CodeExecutions, 2)
	assert.Equal(t, "print('hello')", resp.CodeExecutions[0].Code)
	assert.Equal(t, "hello", resp.CodeExecutions[1].Result)
}

// ============================================================================
// collectStreamWithCallback — adaptive timeout tests
// ============================================================================

func TestCollectStreamWithCallback_InitialResponseTimeout(t *testing.T) {
	ch := make(chan agent.Chunk) // unbuffered, never sent to

	cancelled := false
	cancel := func() { cancelled = true }

	_, err := collectStreamWithCallback(ch, nil, cancel, 50*time.Millisecond, 0)
	require.Error(t, err)
	assert.True(t, cancelled, "cancelStream should have been called")

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, LLMErrorInitialTimeout, poe.Code)
	assert.True(t, poe.Retryable)
	assert.Empty(t, poe.PartialText)
	assert.Empty(t, poe.PartialThinking)
	assert.Contains(t, poe.Error(), "no response from provider")
}

func TestCollectStreamWithCallback_StallTimeout(t *testing.T) {
	ch := make(chan agent.Chunk, 2)
	// Send one chunk immediately, then nothing — the stall timeout should fire.
	ch <- &agent.TextChunk{Content: "partial response"}

	cancelled := false
	cancel := func() { cancelled = true }

	_, err := collectStreamWithCallback(ch, nil, cancel, 0, 50*time.Millisecond)
	require.Error(t, err)
	assert.True(t, cancelled, "cancelStream should have been called")

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, LLMErrorStallTimeout, poe.Code)
	assert.True(t, poe.Retryable)
	assert.Equal(t, "partial response", poe.PartialText)
	assert.Contains(t, poe.Error(), "stream stalled")
}

func TestCollectStreamWithCallback_StallTimeoutPreservesThinking(t *testing.T) {
	ch := make(chan agent.Chunk, 3)
	ch <- &agent.ThinkingChunk{Content: "analyzing..."}
	ch <- &agent.TextChunk{Content: "partial"}

	cancelled := false
	cancel := func() { cancelled = true }

	_, err := collectStreamWithCallback(ch, nil, cancel, 0, 50*time.Millisecond)
	require.Error(t, err)
	assert.True(t, cancelled)

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, LLMErrorStallTimeout, poe.Code)
	assert.Equal(t, "partial", poe.PartialText)
	assert.Equal(t, "analyzing...", poe.PartialThinking)
}

func TestCollectStreamWithCallback_InitialToStallTransition(t *testing.T) {
	ch := make(chan agent.Chunk, 1)

	// Send one chunk after a short delay (within initialResponseTimeout),
	// then stop sending — stallTimeout should fire.
	go func() {
		time.Sleep(20 * time.Millisecond)
		ch <- &agent.TextChunk{Content: "first chunk"}
	}()

	cancelled := false
	cancel := func() { cancelled = true }

	_, err := collectStreamWithCallback(ch, nil, cancel,
		200*time.Millisecond, 50*time.Millisecond)
	require.Error(t, err)
	assert.True(t, cancelled)

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, LLMErrorStallTimeout, poe.Code,
		"should be stall timeout (not initial) since a chunk was received")
	assert.Equal(t, "first chunk", poe.PartialText)
}

func TestCollectStreamWithCallback_ActiveStreamNoTimeout(t *testing.T) {
	ch := make(chan agent.Chunk, 5)
	ch <- &agent.TextChunk{Content: "Hello "}
	ch <- &agent.ThinkingChunk{Content: "thinking..."}
	ch <- &agent.TextChunk{Content: "world"}
	ch <- &agent.UsageChunk{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	close(ch)

	resp, err := collectStreamWithCallback(ch, nil, nil, 200*time.Millisecond, 200*time.Millisecond)
	require.NoError(t, err)
	assert.Equal(t, "Hello world", resp.Text)
	assert.Equal(t, "thinking...", resp.ThinkingText)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, 15, resp.Usage.TotalTokens)
}

// ============================================================================
// detectTextLoop tests
// ============================================================================

func TestDetectTextLoop(t *testing.T) {
	t.Run("no loop in short text", func(t *testing.T) {
		detected, _ := detectTextLoop("Hello world, this is normal text.")
		assert.False(t, detected)
	})

	t.Run("no loop in long non-repetitive text", func(t *testing.T) {
		var b strings.Builder
		for i := 0; i < 200; i++ {
			fmt.Fprintf(&b, "Line %d: unique content here.\n", i)
		}
		detected, _ := detectTextLoop(b.String())
		assert.False(t, detected)
	})

	t.Run("detects exact repetition", func(t *testing.T) {
		pattern := "Wait, I'll just do it.\n\nEnd of thinking.\n\n"
		prefix := "This is the valid start of the response.\n\n"
		text := prefix + strings.Repeat(pattern, 10)
		detected, truncAt := detectTextLoop(text)
		assert.True(t, detected)
		assert.Equal(t, len(prefix), truncAt)
	})

	t.Run("detects real-world Gemini loop pattern", func(t *testing.T) {
		pattern := "Actually, I'll just provide the final response.\n\nWait, I'll just do it.\n\nEnd of thinking.\n\n"
		prefix := "Here is the investigation summary with some real content that should be preserved.\n\n"
		text := prefix + strings.Repeat(pattern, 20)
		detected, truncAt := detectTextLoop(text)
		assert.True(t, detected)
		assert.Equal(t, len(prefix), truncAt)
		assert.Equal(t, prefix, text[:truncAt])
	})

	t.Run("does not trigger below minimum repeats", func(t *testing.T) {
		// Pattern is long enough but only repeats 3 times (below threshold of 5)
		pattern := "This is a long enough pattern that repeats a few times.\n"
		text := "some prefix text\n" + strings.Repeat(pattern, 3)
		detected, _ := detectTextLoop(text)
		assert.False(t, detected)
	})

	t.Run("threshold requires minimum repeats", func(t *testing.T) {
		pattern := strings.Repeat("x", 50) // 50-char pattern
		text := "prefix" + strings.Repeat(pattern, 3)
		detected, _ := detectTextLoop(text)
		// Only 3 repeats, below loopMinRepeats (5)
		assert.False(t, detected)
	})
}

func TestCollectStreamWithCallback_LoopDetection(t *testing.T) {
	pattern := "Wait, I'll just do it.\n\nEnd of thinking.\n\n"
	prefix := "Here is a valid investigation summary.\n\n"

	// Build chunks: valid prefix + loop
	ch := make(chan agent.Chunk, 200)
	ch <- &agent.TextChunk{Content: prefix}
	for i := 0; i < 100; i++ {
		ch <- &agent.TextChunk{Content: pattern}
	}
	close(ch)

	cancelled := false
	cancel := func() { cancelled = true }

	_, err := collectStreamWithCallback(ch, nil, cancel, 0, 0)
	require.Error(t, err)
	assert.True(t, cancelled, "cancelStream should have been called")

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.True(t, poe.IsLoop)
	assert.Equal(t, prefix, poe.PartialText, "partial text should be the valid prefix without the loop")
}

func TestCollectStreamWithCallback_ErrorPreservesPartialOutput(t *testing.T) {
	ch := make(chan agent.Chunk, 5)
	ch <- &agent.TextChunk{Content: "First part of response. "}
	ch <- &agent.TextChunk{Content: "Second part. "}
	ch <- &agent.ThinkingChunk{Content: "Let me think..."}
	ch <- &agent.ErrorChunk{Message: "stream interrupted", Code: "partial_stream_error", Retryable: false}
	close(ch)

	_, err := collectStreamWithCallback(ch, nil, nil, 0, 0)
	require.Error(t, err)

	var poe *PartialOutputError
	require.ErrorAs(t, err, &poe)
	assert.Equal(t, "First part of response. Second part. ", poe.PartialText)
	assert.Equal(t, "Let me think...", poe.PartialThinking)
	assert.False(t, poe.IsLoop)
	assert.Contains(t, poe.Error(), "stream interrupted")
	assert.Equal(t, LLMErrorPartialStreamError, poe.Code)
	assert.False(t, poe.Retryable)
}

// ============================================================================
// buildRetryMessage tests
// ============================================================================

func TestBuildRetryMessage(t *testing.T) {
	t.Run("plain error", func(t *testing.T) {
		msg := buildRetryMessage(fmt.Errorf("connection reset"))
		assert.Empty(t, msg, "no-partial errors must not be injected into the prompt")
	})

	t.Run("loop error", func(t *testing.T) {
		msg := buildRetryMessage(&PartialOutputError{
			Cause:  fmt.Errorf("loop detected"),
			IsLoop: true,
		})
		assert.Contains(t, msg, "repetitive output loop")
		assert.Contains(t, msg, "direct, concise response")
	})

	t.Run("partial output error with text", func(t *testing.T) {
		msg := buildRetryMessage(&PartialOutputError{
			Cause:       fmt.Errorf("Google API 500"),
			PartialText: "Here is my analysis of the issue...",
		})
		assert.NotContains(t, msg, "Google API 500")
		assert.NotContains(t, msg, "Error from previous attempt")
		assert.Contains(t, msg, "Here is my analysis")
		assert.Contains(t, msg, "continue from where you left off")
	})

	t.Run("partial output truncated when long", func(t *testing.T) {
		longText := strings.Repeat("x", 5000)
		msg := buildRetryMessage(&PartialOutputError{
			Cause:       fmt.Errorf("timeout"),
			PartialText: longText,
		})
		assert.Less(t, len(msg), 3000, "message should be truncated")
		assert.Contains(t, msg, "...")
	})

	t.Run("no-partial provider error", func(t *testing.T) {
		msg := buildRetryMessage(&PartialOutputError{
			Cause: fmt.Errorf("Publisher Model not found"),
			Code:  LLMErrorProviderError,
		})
		assert.Empty(t, msg)
	})
}

// ============================================================================
// mergeMetadata tests
// ============================================================================

func TestMergeMetadata(t *testing.T) {
	t.Run("nil extra returns base", func(t *testing.T) {
		base := map[string]interface{}{"source": "native"}
		result := mergeMetadata(base, nil)
		assert.Equal(t, base, result)
	})

	t.Run("nil base returns extra", func(t *testing.T) {
		extra := map[string]interface{}{"forced_conclusion": true}
		result := mergeMetadata(nil, extra)
		assert.Equal(t, extra, result)
	})

	t.Run("both nil returns nil", func(t *testing.T) {
		result := mergeMetadata(nil, nil)
		assert.Nil(t, result)
	})

	t.Run("merges base and extra", func(t *testing.T) {
		base := map[string]interface{}{"source": "native"}
		extra := map[string]interface{}{
			"forced_conclusion": true,
			"iterations_used":   1,
			"max_iterations":    1,
		}
		result := mergeMetadata(base, extra)
		assert.Equal(t, map[string]interface{}{
			"source":            "native",
			"forced_conclusion": true,
			"iterations_used":   1,
			"max_iterations":    1,
		}, result)
	})

	t.Run("extra overrides base on conflict", func(t *testing.T) {
		base := map[string]interface{}{"key": "old"}
		extra := map[string]interface{}{"key": "new"}
		result := mergeMetadata(base, extra)
		assert.Equal(t, "new", result["key"])
	})

	t.Run("does not mutate base", func(t *testing.T) {
		base := map[string]interface{}{"source": "native"}
		extra := map[string]interface{}{"forced_conclusion": true}
		_ = mergeMetadata(base, extra)
		assert.Len(t, base, 1, "base should not be mutated")
		assert.Equal(t, "native", base["source"])
	})
}

func TestCollectStreamWithCallback_AllChunkTypes(t *testing.T) {
	// Comprehensive test: all chunk types in one stream
	var callbacks []string

	callback := func(chunkType string, _ string) {
		callbacks = append(callbacks, chunkType)
	}

	ch := make(chan agent.Chunk, 10)
	ch <- &agent.ThinkingChunk{Content: "Hmm..."}
	ch <- &agent.TextChunk{Content: "Answer: "}
	ch <- &agent.TextChunk{Content: "42"}
	ch <- &agent.ToolCallChunk{CallID: "tc-1", Name: "get_info", Arguments: "{}"}
	ch <- &agent.CodeExecutionChunk{Code: "x = 1", Result: "1"}
	ch <- &agent.GroundingChunk{
		Sources: []agent.GroundingSource{{URI: "http://example.com"}},
	}
	ch <- &agent.UsageChunk{InputTokens: 100, OutputTokens: 50, TotalTokens: 150, ThinkingTokens: 20}
	close(ch)

	resp, err := collectStreamWithCallback(ch, callback, nil, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, "Answer: 42", resp.Text)
	assert.Equal(t, "Hmm...", resp.ThinkingText)
	require.Len(t, resp.ToolCalls, 1)
	require.Len(t, resp.CodeExecutions, 1)
	require.Len(t, resp.Groundings, 1)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, 150, resp.Usage.TotalTokens)
	assert.Equal(t, 20, resp.Usage.ThinkingTokens)

	// Callback should fire for thinking (1) + text (2) = 3 times
	// (Tool calls, code executions, groundings, usage don't trigger callback)
	assert.Equal(t, []string{ChunkTypeThinking, ChunkTypeText, ChunkTypeText}, callbacks)
}

// ============================================================================
// noopEventPublisher — satisfies agent.EventPublisher for streaming-path tests
// ============================================================================

type noopEventPublisher struct{}

// recordingEventPublisher wraps noopEventPublisher and records PublishStreamChunk calls.
type recordingEventPublisher struct {
	noopEventPublisher
	chunkCalls []events.StreamChunkPayload
}

func (noopEventPublisher) PublishTimelineCreated(context.Context, string, events.TimelineCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishTimelineCompleted(context.Context, string, events.TimelineCompletedPayload) error {
	return nil
}
func (noopEventPublisher) PublishStreamChunk(context.Context, string, events.StreamChunkPayload) error {
	return nil
}

func (r *recordingEventPublisher) PublishStreamChunk(_ context.Context, _ string, payload events.StreamChunkPayload) error {
	r.chunkCalls = append(r.chunkCalls, payload)
	return nil
}
func (noopEventPublisher) PublishSessionStatus(context.Context, string, events.SessionStatusPayload) error {
	return nil
}
func (noopEventPublisher) PublishStageStatus(context.Context, string, events.StageStatusPayload) error {
	return nil
}
func (noopEventPublisher) PublishChatCreated(context.Context, string, events.ChatCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishInteractionCreated(context.Context, string, events.InteractionCreatedPayload) error {
	return nil
}
func (noopEventPublisher) PublishSessionProgress(context.Context, events.SessionProgressPayload) error {
	return nil
}
func (noopEventPublisher) PublishExecutionProgress(context.Context, string, events.ExecutionProgressPayload) error {
	return nil
}
func (noopEventPublisher) PublishExecutionStatus(context.Context, string, events.ExecutionStatusPayload) error {
	return nil
}

func (noopEventPublisher) PublishReviewStatus(context.Context, string, events.ReviewStatusPayload) error {
	return nil
}

func (noopEventPublisher) PublishSessionScoreUpdated(context.Context, string, events.SessionScoreUpdatedPayload) error {
	return nil
}

func (noopEventPublisher) PublishSessionPostInvestigationUpdated(context.Context, string, events.SessionPostInvestigationUpdatedPayload) error {
	return nil
}

// contextExpiryErrorLLMClient sends initial chunks immediately, then waits
// for the caller's context to expire before sending an error chunk. This
// deterministically simulates a stream that outlives its parent context
// deadline — no timing margins or sleeps needed.
type contextExpiryErrorLLMClient struct {
	initialChunks []agent.Chunk
	errorMessage  string
}

func (m *contextExpiryErrorLLMClient) Generate(ctx context.Context, _ *agent.GenerateInput) (<-chan agent.Chunk, error) {
	ch := make(chan agent.Chunk, len(m.initialChunks)+1)

	// Send initial chunks immediately (buffered — no blocking).
	for _, c := range m.initialChunks {
		ch <- c
	}

	// Wait for the caller's context to expire, then send the error.
	// This guarantees the error always arrives AFTER context cancellation,
	// regardless of CI speed — fully deterministic.
	go func() {
		<-ctx.Done()
		ch <- &agent.ErrorChunk{Message: m.errorMessage, Code: "timeout", Retryable: false}
		close(ch)
	}()

	return ch, nil
}

func (m *contextExpiryErrorLLMClient) Close() error { return nil }

// ============================================================================
// callLLMWithStreaming — expired-context cleanup test
// ============================================================================

// TestCallLLMWithStreaming_ExpiredContextCleanup verifies the context-detachment
// fix: when the parent context expires and the LLM stream returns an error,
// streaming timeline events must be marked with a terminal status (not stuck at
// "streaming"). Since the context used WithTimeout, ctx.Err() returns
// DeadlineExceeded and events should be marked "timed_out".
//
// Reproduces the bug fixed in streaming.go where markStreamingEventsTerminal
// used the caller's (expired) context for DB cleanup, causing silent failures.
func TestCallLLMWithStreaming_ExpiredContextCleanup(t *testing.T) {
	execCtx := newTestExecCtx(t, nil, nil)
	execCtx.EventPublisher = noopEventPublisher{}

	// Context expires in 500ms — generous margin for the callback to create
	// timeline events in the DB (involves real PostgreSQL queries) even on
	// slow CI. The mock waits on ctx.Done() before sending the error, so the
	// actual test duration equals this timeout, not a separate sleep.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	llm := &contextExpiryErrorLLMClient{
		initialChunks: []agent.Chunk{
			&agent.ThinkingChunk{Content: "analyzing the problem..."},
			&agent.TextChunk{Content: "here is my analysis"},
		},
		errorMessage: "stream deadline exceeded",
	}

	eventSeq := 0
	resp, err := callLLMWithStreaming(ctx, execCtx, llm, &agent.GenerateInput{}, &eventSeq)

	// Stream must return an error.
	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "stream deadline exceeded")

	// Parent context must be expired by now (sanity check).
	require.Error(t, ctx.Err(), "parent context should be expired")

	// Query DB with a fresh context — events must NOT be stuck at "streaming".
	dbEvents, dbErr := execCtx.Services.Timeline.GetAgentTimeline(
		context.Background(), execCtx.ExecutionID,
	)
	require.NoError(t, dbErr)

	// The callback should have created at least one streaming event
	// (thinking or text) before the error arrived.
	require.NotEmpty(t, dbEvents, "expected at least one timeline event to be created")

	for _, evt := range dbEvents {
		assert.NotEqual(t, timelineevent.StatusStreaming, evt.Status,
			"event %s (type=%s) should not be stuck at streaming status", evt.ID, evt.EventType)
		assert.Equal(t, timelineevent.StatusTimedOut, evt.Status,
			"event %s (type=%s) should be marked as timed_out (context deadline exceeded)", evt.ID, evt.EventType)
		assert.Contains(t, evt.Content, "Streaming timed out",
			"event %s content should indicate streaming timeout", evt.ID)
	}
}

// ============================================================================
// callLLMWithStreaming — chunk batching tests
// ============================================================================

func TestCallLLMWithStreaming_ChunkBatching(t *testing.T) {
	t.Run("rapid chunks batched into fewer publishes", func(t *testing.T) {
		recorder := &recordingEventPublisher{}
		execCtx := newTestExecCtx(t, nil, nil)
		execCtx.EventPublisher = recorder

		numChunks := 20
		chunks := make([]agent.Chunk, 0, numChunks+1)
		for i := 0; i < numChunks; i++ {
			chunks = append(chunks, &agent.TextChunk{Content: fmt.Sprintf("chunk-%d ", i)})
		}
		chunks = append(chunks, &agent.UsageChunk{InputTokens: 10, OutputTokens: 20, TotalTokens: 30})

		llm := &mockLLMClient{
			responses: []mockLLMResponse{{chunks: chunks}},
		}

		eventSeq := 0
		resp, err := callLLMWithStreaming(context.Background(), execCtx, llm, &agent.GenerateInput{}, &eventSeq)
		require.NoError(t, err)
		require.NotNil(t, resp)

		var expected strings.Builder
		for i := 0; i < numChunks; i++ {
			fmt.Fprintf(&expected, "chunk-%d ", i)
		}
		assert.Equal(t, expected.String(), resp.Text)

		// Buffered chunks process within a single 100ms flush window,
		// so batching should produce far fewer PublishStreamChunk calls.
		assert.Less(t, len(recorder.chunkCalls), numChunks,
			"expected fewer publishes (%d) than chunks (%d)", len(recorder.chunkCalls), numChunks)

		var totalDelta strings.Builder
		for _, call := range recorder.chunkCalls {
			totalDelta.WriteString(call.Delta)
		}
		assert.Equal(t, expected.String(), totalDelta.String(),
			"concatenated deltas must equal full text")
	})

	t.Run("thinking and text batched independently", func(t *testing.T) {
		recorder := &recordingEventPublisher{}
		execCtx := newTestExecCtx(t, nil, nil)
		execCtx.EventPublisher = recorder

		chunks := []agent.Chunk{
			&agent.ThinkingChunk{Content: "thought-1 "},
			&agent.ThinkingChunk{Content: "thought-2 "},
			&agent.ThinkingChunk{Content: "thought-3 "},
			&agent.TextChunk{Content: "text-1 "},
			&agent.TextChunk{Content: "text-2 "},
			&agent.TextChunk{Content: "text-3 "},
		}

		llm := &mockLLMClient{
			responses: []mockLLMResponse{{chunks: chunks}},
		}

		eventSeq := 0
		resp, err := callLLMWithStreaming(context.Background(), execCtx, llm, &agent.GenerateInput{}, &eventSeq)
		require.NoError(t, err)
		assert.Equal(t, "text-1 text-2 text-3 ", resp.Text)
		assert.Equal(t, "thought-1 thought-2 thought-3 ", resp.ThinkingText)

		var thinkingDeltas, textDeltas strings.Builder
		for _, call := range recorder.chunkCalls {
			if call.EventID != "" {
				// We can distinguish by checking which event ID the delta belongs to;
				// query DB to find out which is thinking vs text.
				dbEvts, dbErr := execCtx.Services.Timeline.GetAgentTimeline(
					context.Background(), execCtx.ExecutionID,
				)
				require.NoError(t, dbErr)
				for _, evt := range dbEvts {
					if evt.ID == call.EventID {
						switch evt.EventType {
						case timelineevent.EventTypeLlmThinking:
							thinkingDeltas.WriteString(call.Delta)
						case timelineevent.EventTypeLlmResponse:
							textDeltas.WriteString(call.Delta)
						}
					}
				}
			}
		}
		assert.Equal(t, "thought-1 thought-2 thought-3 ", thinkingDeltas.String())
		assert.Equal(t, "text-1 text-2 text-3 ", textDeltas.String())
	})

	t.Run("no publisher falls back to simple collection", func(t *testing.T) {
		execCtx := newTestExecCtx(t, nil, nil)
		execCtx.EventPublisher = nil

		llm := &mockLLMClient{
			responses: []mockLLMResponse{{chunks: []agent.Chunk{
				&agent.TextChunk{Content: "hello"},
			}}},
		}

		eventSeq := 0
		resp, err := callLLMWithStreaming(context.Background(), execCtx, llm, &agent.GenerateInput{}, &eventSeq)
		require.NoError(t, err)
		assert.Equal(t, "hello", resp.Text)
		assert.False(t, resp.TextEventCreated)
		assert.False(t, resp.ThinkingEventCreated)
	})

	t.Run("empty deltas do not create events", func(t *testing.T) {
		recorder := &recordingEventPublisher{}
		execCtx := newTestExecCtx(t, nil, nil)
		execCtx.EventPublisher = recorder

		chunks := []agent.Chunk{
			&agent.TextChunk{Content: ""},
			&agent.TextChunk{Content: ""},
			&agent.ThinkingChunk{Content: ""},
		}

		llm := &mockLLMClient{
			responses: []mockLLMResponse{{chunks: chunks}},
		}

		eventSeq := 0
		resp, err := callLLMWithStreaming(context.Background(), execCtx, llm, &agent.GenerateInput{}, &eventSeq)
		require.NoError(t, err)
		assert.Empty(t, resp.Text)
		assert.Empty(t, resp.ThinkingText)
		assert.Empty(t, recorder.chunkCalls, "no PublishStreamChunk calls for empty deltas")
		assert.False(t, resp.TextEventCreated)
		assert.False(t, resp.ThinkingEventCreated)
	})
}

// ============================================================================
// MetricsTokens tests
// ============================================================================

func TestStreamedResponse_MetricsTokens(t *testing.T) {
	t.Run("nil receiver", func(t *testing.T) {
		var s *StreamedResponse
		assert.Nil(t, s.MetricsTokens())
	})

	t.Run("nil LLMResponse", func(t *testing.T) {
		s := &StreamedResponse{}
		assert.Nil(t, s.MetricsTokens())
	})

	t.Run("nil Usage", func(t *testing.T) {
		s := &StreamedResponse{LLMResponse: &LLMResponse{Usage: nil}}
		assert.Nil(t, s.MetricsTokens())
	})

	t.Run("converts usage", func(t *testing.T) {
		s := &StreamedResponse{LLMResponse: &LLMResponse{
			Usage: &agent.TokenUsage{
				InputTokens: 100, OutputTokens: 200, ThinkingTokens: 50,
				CacheReadTokens: 12, CacheCreationTokens: 4,
			},
		}}
		tokens := s.MetricsTokens()
		require.NotNil(t, tokens)
		assert.Equal(t, 100, tokens.Input)
		assert.Equal(t, 200, tokens.Output)
		assert.Equal(t, 50, tokens.Thinking)
		assert.Equal(t, 12, tokens.CacheRead)
		assert.Equal(t, 4, tokens.CacheCreation)
	})
}

func TestMetricsTokens(t *testing.T) {
	t.Run("prefers response tokens", func(t *testing.T) {
		resp := &StreamedResponse{LLMResponse: &LLMResponse{
			Usage: &agent.TokenUsage{InputTokens: 10, OutputTokens: 20},
		}}
		tokens := metricsTokens(resp, nil)
		require.NotNil(t, tokens)
		assert.Equal(t, 10, tokens.Input)
		assert.Equal(t, 20, tokens.Output)
	})

	t.Run("extracts from PartialOutputError", func(t *testing.T) {
		poe := &PartialOutputError{
			Cause: fmt.Errorf("stream error"),
			Usage: &agent.TokenUsage{InputTokens: 5, OutputTokens: 3, ThinkingTokens: 1, CacheReadTokens: 2, CacheCreationTokens: 7},
		}
		tokens := metricsTokens(nil, poe)
		require.NotNil(t, tokens)
		assert.Equal(t, 5, tokens.Input)
		assert.Equal(t, 3, tokens.Output)
		assert.Equal(t, 1, tokens.Thinking)
		assert.Equal(t, 2, tokens.CacheRead)
		assert.Equal(t, 7, tokens.CacheCreation)
	})

	t.Run("nil when no usage anywhere", func(t *testing.T) {
		poe := &PartialOutputError{Cause: fmt.Errorf("error")}
		assert.Nil(t, metricsTokens(nil, poe))
	})

	t.Run("nil on non-PartialOutputError", func(t *testing.T) {
		assert.Nil(t, metricsTokens(nil, fmt.Errorf("generic error")))
	})
}

func TestCallLLMWithStreaming_PromptCacheAND(t *testing.T) {
	tests := []struct {
		name     string
		eligible bool
		enabled  bool
		nilCfg   bool
		want     bool
	}{
		{name: "eligible and enabled", eligible: true, enabled: true, want: true},
		{name: "eligible but cluster off", eligible: true, enabled: false, want: false},
		{name: "ineligible even when enabled", eligible: false, enabled: true, want: false},
		{name: "nil resolved config defaults to enabled", eligible: true, nilCfg: true, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			llm := &mockLLMClient{
				capture: true,
				responses: []mockLLMResponse{{
					chunks: []agent.Chunk{&agent.TextChunk{Content: "ok"}},
				}},
			}
			execCtx := &agent.ExecutionContext{}
			if !tt.nilCfg {
				execCtx.Config = &agent.ResolvedAgentConfig{PromptCachingEnabled: tt.enabled}
			}
			input := &agent.GenerateInput{
				PromptCache:      tt.eligible,
				DisableToolCalls: true,
				Tools:            []agent.ToolDefinition{{Name: "k8s.get_pods"}},
			}
			eventSeq := 0

			_, err := callLLMWithStreaming(t.Context(), execCtx, llm, input, &eventSeq)
			require.NoError(t, err)
			require.Len(t, llm.capturedInputs, 1)
			assert.Equal(t, tt.want, llm.capturedInputs[0].PromptCache)
			assert.True(t, llm.capturedInputs[0].DisableToolCalls)
			require.Equal(t, input.Tools, llm.capturedInputs[0].Tools)
			assert.Equal(t, tt.eligible, input.PromptCache, "caller GenerateInput must not be mutated")
			assert.True(t, input.DisableToolCalls, "caller GenerateInput must not be mutated")
		})
	}
}
