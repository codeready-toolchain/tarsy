package e2e

import (
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/codeready-toolchain/tarsy/pkg/agent"
	"github.com/codeready-toolchain/tarsy/test/e2e/testdata/configs"
)

// ────────────────────────────────────────────────────────────
// Session fields — the exec-summary stage extracts configured fields from the
// final analysis and /status returns them next to labels.
//
//   fields-chain (field_set: incident): investigation → exec summary
//     (LABELS: action) → one field-extraction call
//   plain-chain (no field set): investigation → exec summary, no extra call
// ────────────────────────────────────────────────────────────

func newSessionFieldsApp(t *testing.T, llm *ScriptedLLMClient) *TestApp {
	t.Helper()
	return NewTestApp(t,
		WithConfig(configs.Load(t, "session-fields")),
		WithLLMClient(llm),
		WithMCPServers(map[string]map[string]mcpsdk.ToolHandler{
			"test-mcp": {"noop": StaticToolHandler(`{}`)},
		}),
	)
}

func TestE2E_SessionFields(t *testing.T) {
	llm := NewScriptedLLMClient()
	llm.AddSequential(LLMScriptEntry{
		Chunks: []agent.Chunk{
			&agent.TextChunk{Content: "Investigation complete: checkout and payments saturated node-17.example.internal (CPU 98%)."},
			&agent.UsageChunk{InputTokens: 100, OutputTokens: 40, TotalTokens: 140},
		},
	})
	llm.AddSequential(LLMScriptEntry{
		Chunks: []agent.Chunk{
			&agent.TextChunk{Content: "checkout and payments saturated node-17.\nLABELS: action"},
			&agent.UsageChunk{InputTokens: 60, OutputTokens: 20, TotalTokens: 80},
		},
	})
	// Field extraction: canonicalized key case, a bare string, and a duplicate.
	llm.AddSequential(LLMScriptEntry{
		Chunks: []agent.Chunk{
			&agent.TextChunk{Content: "```json\n{\"Hosts\": \"node-17.example.internal\", \"services\": [\"checkout\", \"payments\", \"checkout\"]}\n```"},
			&agent.UsageChunk{InputTokens: 50, OutputTokens: 15, TotalTokens: 65},
		},
	})

	app := newSessionFieldsApp(t, llm)
	resp := app.SubmitAlert(t, "test-fields", "node-17 CPU above 95%")
	sessionID := resp["session_id"].(string)
	app.WaitForSessionStatus(t, sessionID, "completed")

	wantFields := map[string]interface{}{
		"hosts":    []interface{}{"node-17.example.internal"},
		"services": []interface{}{"checkout", "payments"},
	}

	status := app.GetSessionStatus(t, sessionID)
	assert.Equal(t, "completed", status["status"])
	assert.Equal(t, "checkout and payments saturated node-17.", status["executive_summary"])
	assert.Equal(t, jsonStringSlice([]string{"action"}), status["labels"])
	assert.Equal(t, wantFields, status["fields"])

	session := app.GetSession(t, sessionID)
	assert.Equal(t, wantFields, session["fields"])
	assert.Equal(t, 3, llm.CallCount())

	// Extraction input: the final analysis, the alert and the parsed labels.
	inputs := llm.CapturedInputs()
	require.Len(t, inputs, 3)
	require.Len(t, inputs[2].Messages, 2)
	extractionUser := inputs[2].Messages[1].Content
	assert.Contains(t, extractionUser, "checkout and payments saturated node-17.example.internal (CPU 98%).")
	assert.Contains(t, extractionUser, "node-17 CPU above 95%")
	assert.Contains(t, extractionUser, "Session labels: action")

	// The extraction is its own interaction in the exec-summary stage; the
	// timeline golden shows it adds no timeline events.
	AssertSessionTraceGoldens(t, app, sessionID, "session-fields")
}

func TestE2E_SessionFieldsNoApplicableField(t *testing.T) {
	llm := NewScriptedLLMClient()
	llm.AddSequential(LLMScriptEntry{Text: "Investigation complete: node-17 load was a scheduled backup."})
	llm.AddSequential(LLMScriptEntry{Text: "Scheduled backup caused the load.\nLABELS: noise"})
	// hosts applies to every session, so it is still extracted; services
	// needs the action label and is not offered.
	llm.AddSequential(LLMScriptEntry{Text: `{}`})

	app := newSessionFieldsApp(t, llm)
	resp := app.SubmitAlert(t, "test-fields", "node-17 CPU above 95%")
	sessionID := resp["session_id"].(string)
	app.WaitForSessionStatus(t, sessionID, "completed")

	status := app.GetSessionStatus(t, sessionID)
	assert.Equal(t, jsonStringSlice([]string{"noise"}), status["labels"])
	assert.Equal(t, map[string]interface{}{}, status["fields"])
	inputs := llm.CapturedInputs()
	require.Len(t, inputs, 3)
	assert.NotContains(t, inputs[2].Messages[1].Content, "- services:")
}

func TestE2E_SessionFieldsInvalidResponseIsNull(t *testing.T) {
	llm := NewScriptedLLMClient()
	llm.AddSequential(LLMScriptEntry{Text: "Investigation complete: node-17 overloaded by checkout."})
	llm.AddSequential(LLMScriptEntry{Text: "checkout overloaded node-17.\nLABELS: action"})
	llm.AddSequential(LLMScriptEntry{Text: `{"hosts": ["Node 17"]}`})
	llm.AddSequential(LLMScriptEntry{Text: `{"host": ["node-17"]}`})

	app := newSessionFieldsApp(t, llm)
	resp := app.SubmitAlert(t, "test-fields", "node-17 CPU above 95%")
	sessionID := resp["session_id"].(string)
	app.WaitForSessionStatus(t, sessionID, "completed")

	status := app.GetSessionStatus(t, sessionID)
	assert.Equal(t, "completed", status["status"])
	assert.Equal(t, jsonStringSlice([]string{"action"}), status["labels"], "labels survive a field failure")
	require.Contains(t, status, "fields")
	assert.Nil(t, status["fields"])
	assert.Equal(t, 4, llm.CallCount(), "one extraction call plus one reminder")
}

func TestE2E_SessionFieldsChainWithoutFieldSet(t *testing.T) {
	llm := NewScriptedLLMClient()
	llm.AddSequential(LLMScriptEntry{Text: "Investigation complete: checkout saturated node-17."})
	llm.AddSequential(LLMScriptEntry{Text: "checkout saturated node-17.\nLABELS: action"})

	app := newSessionFieldsApp(t, llm)
	resp := app.SubmitAlert(t, "test-plain", "node-17 CPU above 95%")
	sessionID := resp["session_id"].(string)
	app.WaitForSessionStatus(t, sessionID, "completed")

	status := app.GetSessionStatus(t, sessionID)
	assert.Equal(t, jsonStringSlice([]string{"action"}), status["labels"])
	require.Contains(t, status, "fields", "the fields key is always emitted")
	assert.Nil(t, status["fields"])
	assert.Equal(t, 2, llm.CallCount(), "no extraction call without a field set")

	// The config viewer exposes the catalog and the raw selectors.
	cfg := app.GetSystemConfig(t)
	fieldSets, ok := cfg["field_sets"].(map[string]interface{})
	require.True(t, ok, "field_sets should be a map")
	require.Contains(t, fieldSets, "incident")
	chains := cfg["chains"].(map[string]interface{})
	assert.Equal(t, "incident", chains["fields-chain"].(map[string]interface{})["field_set"])
	assert.NotContains(t, chains["plain-chain"].(map[string]interface{}), "field_set")
}
