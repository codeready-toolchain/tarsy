package config

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitialize(t *testing.T) {
	// Create temporary config directory with valid config files
	configDir := setupTestConfigDir(t)

	// Set required environment variables for all built-in providers
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")
	t.Setenv("KUBECONFIG", "/test/kubeconfig")

	ctx := context.Background()
	cfg, err := Initialize(ctx, configDir)

	require.NoError(t, err)
	require.NotNil(t, cfg)

	// Verify registries are populated
	assert.NotNil(t, cfg.AgentRegistry)
	assert.NotNil(t, cfg.ChainRegistry)
	assert.NotNil(t, cfg.MCPServerRegistry)
	assert.NotNil(t, cfg.LLMProviderRegistry)
	assert.NotNil(t, cfg.SkillRegistry)
	assert.NotNil(t, cfg.Defaults)

	// Verify built-in configs are loaded
	assert.True(t, cfg.AgentRegistry.Has(AgentNameKubernetes))
	assert.True(t, cfg.ChainRegistry.Has("kubernetes"))
	assert.True(t, cfg.MCPServerRegistry.Has("kubernetes-server"))
	assert.True(t, cfg.LLMProviderRegistry.Has("google-default"))

	// Verify stats
	stats := cfg.Stats()
	assert.Greater(t, stats.Agents, 0)
	assert.Greater(t, stats.Chains, 0)
	assert.Greater(t, stats.MCPServers, 0)
	assert.Greater(t, stats.LLMProviders, 0)

	require.Contains(t, cfg.LabelMaps, LabelMapBuiltin)
	assert.False(t, cfg.LabelMaps[LabelMapBuiltin].Multi)
	assert.Equal(t, []string{"watch", "action", "noise"}, []string{
		cfg.LabelMaps[LabelMapBuiltin].Labels[0].Label,
		cfg.LabelMaps[LabelMapBuiltin].Labels[1].Label,
		cfg.LabelMaps[LabelMapBuiltin].Labels[2].Label,
	})
}

func TestInitializeConfigNotFound(t *testing.T) {
	ctx := context.Background()
	_, err := Initialize(ctx, "/nonexistent/directory")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load configuration")
}

func TestInitializeInvalidYAML(t *testing.T) {
	configDir := t.TempDir()

	// Write invalid YAML
	invalidYAML := `{{{`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(invalidYAML), 0644)
	require.NoError(t, err)

	// Create empty llm-providers.yaml
	err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}"), 0644)
	require.NoError(t, err)

	ctx := context.Background()
	_, err = Initialize(ctx, configDir)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to load configuration")
}

func TestInitializeValidationFailure(t *testing.T) {
	configDir := t.TempDir()

	// Write YAML with invalid references
	invalidConfig := `
agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "stage1"
        agents:
          - name: "NonexistentAgent"  # Invalid agent reference
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(invalidConfig), 0644)
	require.NoError(t, err)

	// Create empty llm-providers.yaml
	err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}"), 0644)
	require.NoError(t, err)

	// Set all required environment variables for built-in providers
	// KUBECONFIG not needed: built-in Go strings aren't template-expanded (only YAML files are)
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

	ctx := context.Background()
	_, err = Initialize(ctx, configDir)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation failed")
	assert.Contains(t, err.Error(), "NonexistentAgent")
}

func TestInitialize_UnknownLabelMap(t *testing.T) {
	configDir := t.TempDir()
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(`
defaults:
  llm_provider: "google-default"
  label_map: ghost
agents: {}
agent_chains: {}
`), 0644)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644)
	require.NoError(t, err)

	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

	_, err = Initialize(t.Context(), configDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "configuration validation failed")
	assert.Contains(t, err.Error(), `unknown label map "ghost"`)
}

func TestInitialize_ChatOmitsEnabledAndAgent(t *testing.T) {
	configDir := t.TempDir()
	tarsyYAML := `
agents:
  test-agent:
    mcp_servers: []

agent_chains:
  omitted-chat:
    alert_types: ["omitted-chat"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
    chat:
      llm_provider: google-default
  disabled-chat:
    alert_types: ["disabled-chat"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
    chat:
      enabled: false
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

	cfg, err := Initialize(context.Background(), configDir)
	require.NoError(t, err)

	omitted, err := cfg.GetChain("omitted-chat")
	require.NoError(t, err)
	require.NotNil(t, omitted.Chat)
	assert.True(t, omitted.Chat.IsEnabled())
	assert.Empty(t, omitted.Chat.Agent)
	assert.Equal(t, "google-default", omitted.Chat.LLMProvider)

	disabled, err := cfg.GetChain("disabled-chat")
	require.NoError(t, err)
	require.NotNil(t, disabled.Chat)
	assert.False(t, disabled.Chat.IsEnabled())
}

func TestInitialize_PostInvestigation(t *testing.T) {
	const agentsYAML = `
agents:
  test-agent:
    mcp_servers: []
  helper-agent:
    description: "Helps"
  proposer:
    type: post_investigation
    description: "Proposes changes"
`
	const chainYAML = `
agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
%s
    post_investigation:
      - name: "tuning"
        agent: "proposer"
        min_score: 60
        labels_any: [action, noise]
        labels_none: [watch]
        include_investigation: true
        timeout: 5m
        max_iterations: 8
        sub_agents: [helper-agent]
`
	setup := func(t *testing.T, defaultsYAML, chainScoringYAML string) string {
		t.Helper()
		configDir := t.TempDir()
		tarsyYAML := defaultsYAML + agentsYAML + fmt.Sprintf(chainYAML, chainScoringYAML)
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))
		t.Setenv("GOOGLE_API_KEY", "test-key")
		return configDir
	}

	t.Run("parses entry with chain scoring", func(t *testing.T) {
		configDir := setup(t, "", "    scoring:\n      enabled: true")

		cfg, err := Initialize(context.Background(), configDir)
		require.NoError(t, err)

		chain, err := cfg.GetChain("test-chain")
		require.NoError(t, err)
		require.Len(t, chain.PostInvestigation, 1)
		entry := chain.PostInvestigation[0]
		assert.Equal(t, "tuning", entry.Name)
		assert.Equal(t, "proposer", entry.Agent)
		require.NotNil(t, entry.MinScore)
		assert.Equal(t, 60, *entry.MinScore)
		assert.Equal(t, []string{"action", "noise"}, entry.LabelsAny)
		assert.Equal(t, []string{"watch"}, entry.LabelsNone)
		assert.True(t, entry.IncludeInvestigation)
		assert.Equal(t, 5*time.Minute, entry.Timeout)
		require.NotNil(t, entry.MaxIterations)
		assert.Equal(t, 8, *entry.MaxIterations)
		assert.Equal(t, []string{"helper-agent"}, entry.SubAgents.Names())
	})

	t.Run("scoring enabled via defaults", func(t *testing.T) {
		configDir := setup(t, "defaults:\n  scoring:\n    enabled: true\n", "")

		_, err := Initialize(context.Background(), configDir)
		require.NoError(t, err)
	})

	t.Run("scoring not enabled", func(t *testing.T) {
		configDir := setup(t, "", "")

		_, err := Initialize(context.Background(), configDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires scoring to be enabled")
	})
}

func TestLoadTarsyYAML(t *testing.T) {
	configDir := t.TempDir()

	config := `
defaults:
  llm_provider: "test-provider"
  max_iterations: 25

agents:
  test-agent:
    mcp_servers:
      - "test-server"
    custom_instructions: "Test instructions"

mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "test-command"

agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "stage1"
        agents:
          - name: "test-agent"
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(config), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: configDir}
	tarsyConfig, err := loader.loadTarsyYAML()

	require.NoError(t, err)
	assert.NotNil(t, tarsyConfig.Defaults)
	assert.Equal(t, "test-provider", tarsyConfig.Defaults.LLMProvider)
	assert.Equal(t, 25, *tarsyConfig.Defaults.MaxIterations)
	assert.Len(t, tarsyConfig.Agents, 1)
	assert.Len(t, tarsyConfig.MCPServers, 1)
	assert.Len(t, tarsyConfig.AgentChains, 1)
}

func TestLoadTarsyYAML_OrchestratorFields(t *testing.T) {
	configDir := t.TempDir()

	config := `
defaults:
  llm_provider: "test-provider"
  orchestrator:
    max_concurrent_agents: 5
    agent_timeout: 5m
    max_budget: 30m  # unknown field; ignored by yaml.Unmarshal

agents:
  worker-agent:
    description: "Worker"
    mcp_servers:
      - "test-server"
  orch-agent:
    description: "Orchestrator"
    orchestrator:
      max_concurrent_agents: 3
      agent_timeout: 2m

mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "test-command"

agent_chains:
  test-chain:
    alert_types: ["test"]
    sub_agents: ["worker-agent"]
    stages:
      - name: "stage1"
        sub_agents: ["worker-agent"]
        agents:
          - name: "orch-agent"
            sub_agents: ["worker-agent"]
      - name: "stage2"
        agents:
          - name: "worker-agent"
            type: action
            sub_agents: ["worker-agent"]
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(config), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: configDir}
	cfg, err := loader.loadTarsyYAML()
	require.NoError(t, err)

	// Defaults orchestrator
	require.NotNil(t, cfg.Defaults.Orchestrator)
	assert.Equal(t, 5, *cfg.Defaults.Orchestrator.MaxConcurrentAgents)
	assert.Equal(t, 5*time.Minute, *cfg.Defaults.Orchestrator.AgentTimeout)

	// Agent orchestrator config (orchestrator block is valid on any agent type)
	orch := cfg.Agents["orch-agent"]
	assert.Equal(t, AgentTypeDefault, orch.Type)
	require.NotNil(t, orch.Orchestrator)
	assert.Equal(t, 3, *orch.Orchestrator.MaxConcurrentAgents)
	assert.Equal(t, 2*time.Minute, *orch.Orchestrator.AgentTimeout)

	// Chain-level sub_agents
	chain := cfg.AgentChains["test-chain"]
	assert.Equal(t, SubAgentRefs{{Name: "worker-agent"}}, chain.SubAgents)

	// Stage-level sub_agents
	assert.Equal(t, SubAgentRefs{{Name: "worker-agent"}}, chain.Stages[0].SubAgents)

	// Stage-agent-level sub_agents
	assert.Equal(t, SubAgentRefs{{Name: "worker-agent"}}, chain.Stages[0].Agents[0].SubAgents)

	// Stage-agent type override parsed from YAML
	stage2Agent := chain.Stages[1].Agents[0]
	assert.Equal(t, "worker-agent", stage2Agent.Name)
	assert.Equal(t, AgentTypeAction, stage2Agent.Type)

	// Stage 1 agent has no type override
	assert.Equal(t, AgentType(""), chain.Stages[0].Agents[0].Type)
}

func TestLoadTarsyYAML_SubAgentRefsLongForm(t *testing.T) {
	configDir := t.TempDir()

	yamlContent := `
agents:
  worker-agent:
    description: "Worker"
  analyzer:
    description: "Analyzer"
  orch-agent:
    type: orchestrator
    description: "Orchestrator"

agent_chains:
  test-chain:
    alert_types: ["test"]
    sub_agents:
      - name: worker-agent
        max_iterations: 5
        llm_provider: fast-provider
      - analyzer
    stages:
      - name: "stage1"
        sub_agents:
          - name: analyzer
            llm_backend: langchain
            mcp_servers: [grafana]
        agents:
          - name: "orch-agent"
            sub_agents:
              - name: worker-agent
                max_iterations: 3
              - name: analyzer
                llm_provider: cheap-provider
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(yamlContent), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: configDir}
	cfg, err := loader.loadTarsyYAML()
	require.NoError(t, err)

	chain := cfg.AgentChains["test-chain"]

	// Chain-level: mixed long-form + short-form
	require.Len(t, chain.SubAgents, 2)
	assert.Equal(t, "worker-agent", chain.SubAgents[0].Name)
	assert.Equal(t, "fast-provider", chain.SubAgents[0].LLMProvider)
	assert.Equal(t, 5, *chain.SubAgents[0].MaxIterations)
	assert.Equal(t, "analyzer", chain.SubAgents[1].Name)
	assert.Empty(t, chain.SubAgents[1].LLMProvider)

	// Stage-level: long-form with llm_backend and mcp_servers
	stageRefs := chain.Stages[0].SubAgents
	require.Len(t, stageRefs, 1)
	assert.Equal(t, "analyzer", stageRefs[0].Name)
	assert.Equal(t, LLMBackendLangChain, stageRefs[0].LLMBackend)
	assert.Equal(t, []string{"grafana"}, stageRefs[0].MCPServers)

	// Stage-agent-level: long-form overrides
	agentRefs := chain.Stages[0].Agents[0].SubAgents
	require.Len(t, agentRefs, 2)
	assert.Equal(t, "worker-agent", agentRefs[0].Name)
	assert.Equal(t, 3, *agentRefs[0].MaxIterations)
	assert.Equal(t, "analyzer", agentRefs[1].Name)
	assert.Equal(t, "cheap-provider", agentRefs[1].LLMProvider)
}

func TestLoadLLMProvidersYAML(t *testing.T) {
	configDir := t.TempDir()

	config := `
llm_providers:
  test-provider:
    type: google
    model: test-model
    api_key_env: TEST_API_KEY
    reasoning_effort: " high "
`
	err := os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte(config), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: configDir}
	providers, err := loader.loadLLMProvidersYAML()

	require.NoError(t, err)
	assert.Len(t, providers, 1)
	provider := providers["test-provider"]
	assert.Equal(t, LLMProviderTypeGoogle, provider.Type)
	assert.Equal(t, "test-model", provider.Model)
	assert.Equal(t, "TEST_API_KEY", provider.APIKeyEnv)
	assert.Equal(t, " high ", provider.ReasoningEffort)
}

func TestEnvironmentVariableInterpolationInConfig(t *testing.T) {
	configDir := t.TempDir()

	config := `
mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "{{.TEST_COMMAND}}"
      args:
        - "{{.TEST_ARG1}}"
        - "{{.TEST_ARG2}}"
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(config), 0644)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}"), 0644)
	require.NoError(t, err)

	// Set environment variables
	t.Setenv("TEST_COMMAND", "test-cmd")
	t.Setenv("TEST_ARG1", "arg1-value")
	t.Setenv("TEST_ARG2", "arg2-value")
	// Set all required environment variables for built-in providers
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

	ctx := context.Background()
	cfg, err := Initialize(ctx, configDir)

	require.NoError(t, err)
	server, err := cfg.MCPServerRegistry.Get("test-server")
	require.NoError(t, err)
	assert.Equal(t, "test-cmd", server.Transport.Command)
	assert.Equal(t, []string{"arg1-value", "arg2-value"}, server.Transport.Args)
}

// TestLoadYAMLWithMalformedTemplates verifies that loadYAML properly handles
// malformed template syntax by passing it through to the YAML parser.
// This tests the integration between ExpandEnv's pass-through behavior and loadYAML.
func TestLoadYAMLWithMalformedTemplates(t *testing.T) {
	tests := []struct {
		name          string
		yamlContent   string
		expectSuccess bool
		description   string
	}{
		{
			name: "malformed template but valid YAML - should succeed",
			yamlContent: `
mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "test-cmd"
      # Unclosed template, but YAML parser treats it as a string
      args: ["{{.UNCLOSED_VAR"]
`,
			expectSuccess: true,
			description:   "Malformed template passed through, YAML is valid",
		},
		{
			name: "valid YAML without templates - should succeed",
			yamlContent: `
mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "test-cmd"
      args: ["arg1", "arg2"]
`,
			expectSuccess: true,
			description:   "No templates, just valid YAML",
		},
		{
			name: "malformed template AND invalid YAML - should fail",
			yamlContent: `
mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "test-cmd"
      args: ["{{.UNCLOSED"
        invalid: indentation
`,
			expectSuccess: false,
			description:   "Both malformed template and invalid YAML - YAML parser catches it",
		},
		{
			name: "valid template syntax - should succeed and expand",
			yamlContent: `
mcp_servers:
  test-server:
    transport:
      type: "stdio"
      command: "{{.TEST_CMD}}"
      args: ["{{.TEST_ARG}}"]
`,
			expectSuccess: true,
			description:   "Valid template syntax should expand successfully",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temp directory and file
			dir := t.TempDir()
			testFile := filepath.Join(dir, "test.yaml")
			err := os.WriteFile(testFile, []byte(tt.yamlContent), 0644)
			require.NoError(t, err)

			// Set environment variables for valid template expansion
			t.Setenv("TEST_CMD", "expanded-cmd")
			t.Setenv("TEST_ARG", "expanded-arg")

			// Create loader and attempt to load YAML
			loader := &configLoader{configDir: dir}
			var result TarsyYAMLConfig
			err = loader.loadYAML("test.yaml", &result)

			if tt.expectSuccess {
				assert.NoError(t, err, "Expected loadYAML to succeed: %s", tt.description)
				if err == nil {
					// Verify the YAML was parsed
					assert.NotNil(t, result.MCPServers, "MCPServers should be parsed")
				}
			} else {
				assert.Error(t, err, "Expected loadYAML to fail: %s", tt.description)
			}
		})
	}
}

// TestLoadYAMLExpandEnvIntegration verifies that loadYAML correctly calls ExpandEnv
// and receives the original data back when template parsing fails.
func TestLoadYAMLExpandEnvIntegration(t *testing.T) {
	dir := t.TempDir()

	// Test case 1: Malformed template that ExpandEnv passes through
	malformedYAML := `
mcp_servers:
  server1:
    transport:
      type: "stdio"
      command: "cmd"
      args: ["{{.MALFORMED"]
    notes: "This has an unclosed template but valid YAML structure"
`
	testFile1 := filepath.Join(dir, "malformed.yaml")
	err := os.WriteFile(testFile1, []byte(malformedYAML), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: dir}
	var result1 TarsyYAMLConfig
	err = loader.loadYAML("malformed.yaml", &result1)

	// Should succeed because YAML is valid even though template is malformed
	assert.NoError(t, err, "loadYAML should succeed with malformed template but valid YAML")
	assert.NotNil(t, result1.MCPServers)
	assert.Contains(t, result1.MCPServers, "server1")

	// The malformed template should be preserved in the parsed data
	assert.Equal(t, "{{.MALFORMED", result1.MCPServers["server1"].Transport.Args[0],
		"Malformed template should be preserved as literal string")

	// Test case 2: Valid template that ExpandEnv processes
	validYAML := `
mcp_servers:
  server2:
    transport:
      type: "stdio"
      command: "{{.TEST_COMMAND}}"
      args: ["{{.TEST_ARG1}}"]
`
	testFile2 := filepath.Join(dir, "valid.yaml")
	err = os.WriteFile(testFile2, []byte(validYAML), 0644)
	require.NoError(t, err)

	t.Setenv("TEST_COMMAND", "expanded-command")
	t.Setenv("TEST_ARG1", "expanded-arg")

	var result2 TarsyYAMLConfig
	err = loader.loadYAML("valid.yaml", &result2)

	assert.NoError(t, err, "loadYAML should succeed with valid template")
	assert.NotNil(t, result2.MCPServers)
	assert.Contains(t, result2.MCPServers, "server2")

	// Valid templates should be expanded
	assert.Equal(t, "expanded-command", result2.MCPServers["server2"].Transport.Command,
		"Valid template should be expanded")
	assert.Equal(t, "expanded-arg", result2.MCPServers["server2"].Transport.Args[0],
		"Valid template should be expanded")
}

// TestLoadYAMLPreservesOriginalDataOnTemplateError verifies that when ExpandEnv
// returns original data due to template errors, loadYAML receives that exact data
// and the YAML parser processes it correctly.
func TestLoadYAMLPreservesOriginalDataOnTemplateError(t *testing.T) {
	dir := t.TempDir()

	// YAML with various malformed templates that should all pass through
	yamlContent := `
mcp_servers:
  test1:
    transport:
      type: "stdio"
      command: "cmd1"
      args: ["{{.UNCLOSED"]
  test2:
    transport:
      type: "stdio"
      command: "cmd2"
      args: ["{{.VAR1", "{{.VAR2}"]
  test3:
    transport:
      type: "stdio"
      command: "cmd3"
      args: ["{{", "}}", "{{.}}"]
`
	testFile := filepath.Join(dir, "malformed-multi.yaml")
	err := os.WriteFile(testFile, []byte(yamlContent), 0644)
	require.NoError(t, err)

	// Set env vars (but they shouldn't be expanded due to malformed syntax)
	t.Setenv("UNCLOSED", "should-not-appear")
	t.Setenv("VAR1", "should-not-appear")
	t.Setenv("VAR2", "should-not-appear")

	loader := &configLoader{configDir: dir}
	var result TarsyYAMLConfig
	err = loader.loadYAML("malformed-multi.yaml", &result)

	// Should succeed - YAML structure is valid even with malformed templates
	require.NoError(t, err, "loadYAML should succeed when YAML structure is valid")

	// Verify all malformed templates are preserved as literal strings
	assert.Equal(t, "{{.UNCLOSED", result.MCPServers["test1"].Transport.Args[0],
		"Malformed template should be preserved")
	assert.Equal(t, "{{.VAR1", result.MCPServers["test2"].Transport.Args[0],
		"Malformed template should be preserved")
	assert.Equal(t, "{{.VAR2}", result.MCPServers["test2"].Transport.Args[1],
		"Malformed template should be preserved")
	assert.Equal(t, "{{", result.MCPServers["test3"].Transport.Args[0],
		"Malformed template should be preserved")
	assert.Equal(t, "}}", result.MCPServers["test3"].Transport.Args[1],
		"Malformed template should be preserved")

	// Verify env vars did NOT leak through
	assert.NotContains(t, result.MCPServers["test1"].Transport.Args[0], "should-not-appear")
	assert.NotContains(t, result.MCPServers["test2"].Transport.Args[0], "should-not-appear")
}

// TestQueueConfigMerging verifies that partial queue config properly merges with defaults
func TestQueueConfigMerging(t *testing.T) {
	tests := []struct {
		name                string
		queueYAML           string
		expectWorkerCount   int
		expectMaxConcurrent int
		expectPollInterval  string
		expectJitter        string
	}{
		{
			name:                "nil queue config uses all defaults",
			queueYAML:           "",
			expectWorkerCount:   5,
			expectMaxConcurrent: 5,
			expectPollInterval:  "1s",
			expectJitter:        "500ms",
		},
		{
			name: "partial queue config merges with defaults",
			queueYAML: `
queue:
  worker_count: 10`,
			expectWorkerCount:   10,      // overridden
			expectMaxConcurrent: 5,       // default
			expectPollInterval:  "1s",    // default
			expectJitter:        "500ms", // default
		},
		{
			name: "multiple fields override preserves unset defaults",
			queueYAML: `
queue:
  worker_count: 20
  max_concurrent_sessions: 15`,
			expectWorkerCount:   20,      // overridden
			expectMaxConcurrent: 15,      // overridden
			expectPollInterval:  "1s",    // default
			expectJitter:        "500ms", // default
		},
		{
			name: "all fields can be overridden",
			queueYAML: `
queue:
  worker_count: 3
  max_concurrent_sessions: 10
  poll_interval: 2s
  poll_interval_jitter: 1s`,
			expectWorkerCount:   3,
			expectMaxConcurrent: 10,
			expectPollInterval:  "2s",
			expectJitter:        "1s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()

			// Create tarsy.yaml with queue config
			tarsyYAML := `
defaults:
  llm_provider: "google-default"

agents: {}
mcp_servers: {}
agent_chains: {}
` + tt.queueYAML

			err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(tarsyYAML), 0644)
			require.NoError(t, err)

			// Create minimal llm-providers.yaml
			err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}"), 0644)
			require.NoError(t, err)

			// Set all required environment variables
			t.Setenv("GOOGLE_API_KEY", "test-key")
			t.Setenv("OPENAI_API_KEY", "test-key")
			t.Setenv("ANTHROPIC_API_KEY", "test-key")
			t.Setenv("XAI_API_KEY", "test-key")
			t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
			t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

			ctx := context.Background()
			cfg, err := Initialize(ctx, configDir)

			require.NoError(t, err)
			require.NotNil(t, cfg.Queue)

			// Verify queue config values
			assert.Equal(t, tt.expectWorkerCount, cfg.Queue.WorkerCount,
				"WorkerCount should be %d", tt.expectWorkerCount)
			assert.Equal(t, tt.expectMaxConcurrent, cfg.Queue.MaxConcurrentSessions,
				"MaxConcurrentSessions should be %d", tt.expectMaxConcurrent)
			assert.Equal(t, tt.expectPollInterval, cfg.Queue.PollInterval.String(),
				"PollInterval should be %s", tt.expectPollInterval)
			assert.Equal(t, tt.expectJitter, cfg.Queue.PollIntervalJitter.String(),
				"PollIntervalJitter should be %s", tt.expectJitter)
		})
	}
}

// Helper function to set up test config directory
func setupTestConfigDir(t *testing.T) string {
	dir := t.TempDir()

	// Create minimal valid tarsy.yaml
	tarsyYAML := `
defaults:
  llm_provider: "google-default"
  max_iterations: 20

agents: {}
mcp_servers: {}
agent_chains: {}
`
	err := os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644)
	require.NoError(t, err)

	// Create minimal valid llm-providers.yaml
	llmYAML := `
llm_providers: {}
`
	err = os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte(llmYAML), 0644)
	require.NoError(t, err)

	return dir
}

func TestResolveGitHubConfig(t *testing.T) {
	t.Run("nil system config uses defaults", func(t *testing.T) {
		cfg := resolveGitHubConfig(nil)
		assert.Equal(t, "GITHUB_TOKEN", cfg.TokenEnv)
	})

	t.Run("nil github section uses defaults", func(t *testing.T) {
		sys := &SystemYAMLConfig{}
		cfg := resolveGitHubConfig(sys)
		assert.Equal(t, "GITHUB_TOKEN", cfg.TokenEnv)
	})

	t.Run("custom token_env is used", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			GitHub: &GitHubYAMLConfig{TokenEnv: "MY_GH_TOKEN"},
		}
		cfg := resolveGitHubConfig(sys)
		assert.Equal(t, "MY_GH_TOKEN", cfg.TokenEnv)
	})

	t.Run("empty token_env falls back to default", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			GitHub: &GitHubYAMLConfig{TokenEnv: ""},
		}
		cfg := resolveGitHubConfig(sys)
		assert.Equal(t, "GITHUB_TOKEN", cfg.TokenEnv)
	})
}

func TestResolveRunbooksConfig(t *testing.T) {
	t.Run("nil system config uses defaults", func(t *testing.T) {
		cfg := resolveRunbooksConfig(nil)
		assert.Equal(t, "", cfg.RepoURL)
		assert.Equal(t, 1*time.Minute, cfg.CacheTTL)
		assert.Equal(t, []string{"github.com", "raw.githubusercontent.com"}, cfg.AllowedDomains)
	})

	t.Run("nil runbooks section uses defaults", func(t *testing.T) {
		sys := &SystemYAMLConfig{}
		cfg := resolveRunbooksConfig(sys)
		assert.Equal(t, "", cfg.RepoURL)
		assert.Equal(t, 1*time.Minute, cfg.CacheTTL)
	})

	t.Run("full config overrides defaults", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			Runbooks: &RunbooksYAMLConfig{
				RepoURL:        "https://github.com/org/repo/tree/main/runbooks",
				CacheTTL:       "5m",
				AllowedDomains: []string{"github.com"},
			},
		}
		cfg := resolveRunbooksConfig(sys)
		assert.Equal(t, "https://github.com/org/repo/tree/main/runbooks", cfg.RepoURL)
		assert.Equal(t, 5*time.Minute, cfg.CacheTTL)
		assert.Equal(t, []string{"github.com"}, cfg.AllowedDomains)
	})

	t.Run("partial config keeps defaults for unset fields", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			Runbooks: &RunbooksYAMLConfig{
				RepoURL: "https://github.com/org/repo/tree/main/runbooks",
			},
		}
		cfg := resolveRunbooksConfig(sys)
		assert.Equal(t, "https://github.com/org/repo/tree/main/runbooks", cfg.RepoURL)
		assert.Equal(t, 1*time.Minute, cfg.CacheTTL)
		assert.Equal(t, []string{"github.com", "raw.githubusercontent.com"}, cfg.AllowedDomains)
	})

	t.Run("invalid cache_ttl keeps default", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			Runbooks: &RunbooksYAMLConfig{
				CacheTTL: "not-a-duration",
			},
		}
		cfg := resolveRunbooksConfig(sys)
		assert.Equal(t, 1*time.Minute, cfg.CacheTTL)
	})
}

func TestResolveRetentionConfig(t *testing.T) {
	t.Run("nil system config uses defaults", func(t *testing.T) {
		cfg := resolveRetentionConfig(nil)
		assert.Equal(t, 365, cfg.SessionRetentionDays)
		assert.Equal(t, 1*time.Hour, cfg.EventTTL)
		assert.Equal(t, 12*time.Hour, cfg.CleanupInterval)
	})

	t.Run("nil retention section uses defaults", func(t *testing.T) {
		sys := &SystemYAMLConfig{}
		cfg := resolveRetentionConfig(sys)
		assert.Equal(t, 365, cfg.SessionRetentionDays)
		assert.Equal(t, 1*time.Hour, cfg.EventTTL)
		assert.Equal(t, 12*time.Hour, cfg.CleanupInterval)
	})

	t.Run("full config overrides defaults", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			Retention: &RetentionConfig{
				SessionRetentionDays: 90,
				EventTTL:             30 * time.Minute,
				CleanupInterval:      6 * time.Hour,
			},
		}
		cfg := resolveRetentionConfig(sys)
		assert.Equal(t, 90, cfg.SessionRetentionDays)
		assert.Equal(t, 30*time.Minute, cfg.EventTTL)
		assert.Equal(t, 6*time.Hour, cfg.CleanupInterval)
	})

	t.Run("partial config keeps defaults for unset fields", func(t *testing.T) {
		sys := &SystemYAMLConfig{
			Retention: &RetentionConfig{
				SessionRetentionDays: 180,
			},
		}
		cfg := resolveRetentionConfig(sys)
		assert.Equal(t, 180, cfg.SessionRetentionDays)
		assert.Equal(t, 1*time.Hour, cfg.EventTTL)
		assert.Equal(t, 12*time.Hour, cfg.CleanupInterval)
	})
}

func TestResolveHolidays(t *testing.T) {
	t.Run("nil system uses defaults", func(t *testing.T) {
		got := resolveHolidays(nil)
		assert.Equal(t, DefaultHolidays(), got)
	})

	t.Run("empty holidays uses defaults", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{})
		assert.Equal(t, DefaultHolidays(), got)
	})

	t.Run("non-empty holidays replace defaults", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{
			Holidays: []Holiday{
				{Date: "07-04", Name: "Independence Day"},
				{Date: "12-25", Name: "Christmas"},
			},
		})
		assert.Equal(t, []Holiday{
			{Date: "07-04", Name: "Independence Day"},
			{Date: "12-25", Name: "Christmas"},
		}, got)
	})

	t.Run("entries with empty date or name are skipped", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{
			Holidays: []Holiday{
				{Date: "", Name: "Broken"},
				{Date: "12-25", Name: ""},
				{Date: "01-01", Name: "New Year's Day"},
			},
		})
		assert.Equal(t, []Holiday{{Date: "01-01", Name: "New Year's Day"}}, got)
	})

	t.Run("all invalid entries fall back to defaults", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{
			Holidays: []Holiday{{Date: "", Name: ""}},
		})
		assert.Equal(t, DefaultHolidays(), got)
	})

	t.Run("malformed and calendar-invalid dates are skipped", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{
			Holidays: []Holiday{
				{Date: "7-04", Name: "Unpadded July 4"},
				{Date: "02-30", Name: "Impossible day"},
				{Date: "13-01", Name: "Invalid month"},
				{Date: "07-04", Name: "Independence Day"},
			},
		})
		assert.Equal(t, []Holiday{{Date: "07-04", Name: "Independence Day"}}, got)
	})

	t.Run("all malformed dates fall back to defaults", func(t *testing.T) {
		got := resolveHolidays(&SystemYAMLConfig{
			Holidays: []Holiday{
				{Date: "7-04", Name: "Bad"},
				{Date: "02-30", Name: "Also bad"},
			},
		})
		assert.Equal(t, DefaultHolidays(), got)
	})
}

func TestHolidaysYAMLLoading(t *testing.T) {
	t.Run("explicit holidays replace defaults", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  holidays:
    - date: "12-25"
      name: "Christmas"
    - date: "01-01"
      name: "New Year's Day"
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, []Holiday{
			{Date: "12-25", Name: "Christmas"},
			{Date: "01-01", Name: "New Year's Day"},
		}, cfg.Holidays)
	})

	t.Run("omitted holidays use defaults", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  dashboard_url: "https://tarsy.example.com"
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		assert.Equal(t, DefaultHolidays(), cfg.Holidays)
	})

	t.Run("christmas break product list loads end to end", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  holidays:
    - date: "12-24"
      name: "Christmas Eve"
    - date: "12-25"
      name: "Christmas"
    - date: "12-26"
      name: "Christmas holiday"
    - date: "12-27"
      name: "Christmas holiday"
    - date: "12-28"
      name: "Christmas holiday"
    - date: "12-29"
      name: "Christmas holiday"
    - date: "12-30"
      name: "Christmas holiday"
    - date: "12-31"
      name: "New Year's Eve"
    - date: "01-01"
      name: "New Year's Day"
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.Len(t, cfg.Holidays, 9)
		assert.Equal(t, "12-24", cfg.Holidays[0].Date)
		assert.Equal(t, "01-01", cfg.Holidays[8].Date)
		assert.NotEqual(t, DefaultHolidays(), cfg.Holidays)
	})
}

func TestSystemConfigYAMLLoading(t *testing.T) {
	t.Run("system section parsed from YAML", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  github:
    token_env: "CUSTOM_TOKEN"
  runbooks:
    repo_url: "https://github.com/org/repo/tree/main/runbooks"
    cache_ttl: "2m"
    allowed_domains:
      - "github.com"
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.GitHub)
		assert.Equal(t, "CUSTOM_TOKEN", cfg.GitHub.TokenEnv)

		require.NotNil(t, cfg.Runbooks)
		assert.Equal(t, "https://github.com/org/repo/tree/main/runbooks", cfg.Runbooks.RepoURL)
		assert.Equal(t, 2*time.Minute, cfg.Runbooks.CacheTTL)
		assert.Equal(t, []string{"github.com"}, cfg.Runbooks.AllowedDomains)
	})

	t.Run("no system section uses defaults", func(t *testing.T) {
		dir := setupTestConfigDir(t)

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.GitHub)
		assert.Equal(t, "GITHUB_TOKEN", cfg.GitHub.TokenEnv)

		require.NotNil(t, cfg.Runbooks)
		assert.Equal(t, "", cfg.Runbooks.RepoURL)
		assert.Equal(t, 1*time.Minute, cfg.Runbooks.CacheTTL)

		require.NotNil(t, cfg.CostEstimation)
		assert.True(t, cfg.CostEstimation.Enabled, "cost estimation enabled by default when omitted")
	})

	t.Run("cost_estimation block parsed from YAML", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  cost_estimation:
    enabled: false
    model_rates:
      gemini-3.1-pro-preview:
        input_per_million: 2.0
        output_per_million: 12.0
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.CostEstimation)
		assert.False(t, cfg.CostEstimation.Enabled)
		require.Contains(t, cfg.CostEstimation.ModelRates, "gemini-3.1-pro-preview")
		assert.Equal(t, 2.0, cfg.CostEstimation.ModelRates["gemini-3.1-pro-preview"].InputPerMillion)
		assert.Equal(t, 12.0, cfg.CostEstimation.ModelRates["gemini-3.1-pro-preview"].OutputPerMillion)
	})

	t.Run("cost_estimation enabled true when block present without enabled", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  cost_estimation:
    model_rates:
      gpt-4o:
        input_per_million: 2.5
        output_per_million: 10.0
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.CostEstimation)
		assert.True(t, cfg.CostEstimation.Enabled)
	})

	t.Run("prompt_caching enabled true when omitted", func(t *testing.T) {
		dir := setupTestConfigDir(t)

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.PromptCaching)
		assert.True(t, cfg.PromptCaching.Enabled, "prompt caching enabled by default when omitted")
	})

	t.Run("prompt_caching block parsed from YAML", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  prompt_caching:
    enabled: false
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.PromptCaching)
		assert.False(t, cfg.PromptCaching.Enabled)
	})

	t.Run("prompt_caching enabled true when block present without enabled", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  prompt_caching: {}
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.PromptCaching)
		assert.True(t, cfg.PromptCaching.Enabled)
	})

	t.Run("cost_estimation promotions parsed from YAML", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  cost_estimation:
    enabled: true
    promotions:
      - id: gemini-3.7-flash-intro
        model: gemini-3.7-flash
        start: "2026-08-01"
        end: "2026-10-01"
        input_per_million: 0.75
        output_per_million: 3.75
      - model: open-start-model
        end: "2027-01-01"
        input_per_million: 1.0
        output_per_million: 2.0
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		require.NotNil(t, cfg.CostEstimation)
		require.Len(t, cfg.CostEstimation.Promotions, 2)

		p0 := cfg.CostEstimation.Promotions[0]
		assert.Equal(t, "gemini-3.7-flash-intro", p0.ID)
		assert.Equal(t, "gemini-3.7-flash", p0.Model)
		assert.Equal(t, "2026-08-01", p0.Start)
		assert.Equal(t, "2026-10-01", p0.End)
		assert.Equal(t, 0.75, p0.InputPerMillion)
		assert.Equal(t, 3.75, p0.OutputPerMillion)

		p1 := cfg.CostEstimation.Promotions[1]
		assert.Empty(t, p1.ID)
		assert.Equal(t, "open-start-model", p1.Model)
		assert.Empty(t, p1.Start)
		assert.Equal(t, "2027-01-01", p1.End)
	})

	t.Run("cost_estimation overlapping promotions fail validation", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
system:
  cost_estimation:
    promotions:
      - model: same-model
        start: "2026-08-01"
        end: "2026-10-01"
        input_per_million: 1.0
        output_per_million: 1.0
      - model: same-model
        start: "2026-09-01"
        end: "2026-11-01"
        input_per_million: 2.0
        output_per_million: 2.0
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers: {}
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		err = NewValidator(cfg).validateCostEstimation()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "overlapping windows")
	})
}

func TestLoadAppliesSummarizationDefaults(t *testing.T) {
	t.Run("MCP server omitted size_threshold_tokens gets 5000", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
defaults:
  llm_provider: "google-default"
  max_iterations: 20
agents: {}
mcp_servers:
  my-server:
    transport:
      type: "http"
      url: "https://example.com/mcp"
    summarization:
      summary_max_token_limit: 1200
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		server, err := cfg.MCPServerRegistry.Get("my-server")
		require.NoError(t, err)
		require.NotNil(t, server.Summarization)
		assert.Nil(t, server.Summarization.Enabled, "Enabled should be nil when omitted from YAML")
		assert.False(t, server.Summarization.SummarizationDisabled(), "nil Enabled means enabled by default")
		assert.Equal(t, DefaultSizeThresholdTokens, server.Summarization.SizeThresholdTokens,
			"size_threshold_tokens should default to %d when not specified", DefaultSizeThresholdTokens)
		assert.Equal(t, 1200, server.Summarization.SummaryMaxTokenLimit)
	})

	t.Run("defaults.summarization parses provider and does not get size filler", func(t *testing.T) {
		dir := t.TempDir()

		tarsyYAML := `
defaults:
  llm_provider: "google-default"
  summarization:
    llm_provider: "google-default"
    llm_backend: "google-native"
agents: {}
mcp_servers:
  my-server:
    transport:
      type: "http"
      url: "https://example.com/mcp"
    summarization:
      llm_provider: "google-default"
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.Defaults)
		require.NotNil(t, cfg.Defaults.Summarization)
		assert.Equal(t, "google-default", cfg.Defaults.Summarization.LLMProvider)
		assert.Equal(t, LLMBackendNativeGemini, cfg.Defaults.Summarization.LLMBackend)
		assert.Nil(t, cfg.Defaults.Summarization.Enabled)
		assert.Zero(t, cfg.Defaults.Summarization.SizeThresholdTokens,
			"size-threshold filler must stay MCP-server only")
		assert.Zero(t, cfg.Defaults.Summarization.SummaryMaxTokenLimit)

		server, err := cfg.MCPServerRegistry.Get("my-server")
		require.NoError(t, err)
		require.NotNil(t, server.Summarization)
		assert.Equal(t, "google-default", server.Summarization.LLMProvider)
		assert.Empty(t, server.Summarization.LLMBackend,
			"omitted server llm_backend stays empty; loader must not copy defaults.summarization.llm_backend")
		assert.Equal(t, DefaultSizeThresholdTokens, server.Summarization.SizeThresholdTokens)
	})
}

func TestLoadTarsyYAML_FallbackProviders(t *testing.T) {
	configDir := t.TempDir()

	yamlContent := `
defaults:
  llm_provider: "test-provider"
  fallback_providers:
    - provider: "fb-defaults"
      backend: "google-native"
    - provider: "fb-defaults-omit"

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    fallback_providers:
      - provider: "fb-chain-1"
        backend: "langchain"
      - provider: "fb-chain-2"
        backend: "google-native"
    stages:
      - name: "stage1"
        fallback_providers:
          - provider: "fb-stage"
            backend: "langchain"
        agents:
          - name: "test-agent"
            fallback_providers:
              - provider: "fb-agent-1"
                backend: "google-native"
              - provider: "fb-agent-2"
                backend: "langchain"
              - provider: "fb-agent-3"
                backend: "google-native"
`
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(yamlContent), 0644)
	require.NoError(t, err)

	loader := &configLoader{configDir: configDir}
	cfg, err := loader.loadTarsyYAML()
	require.NoError(t, err)

	// Defaults-level: explicit backend and omitted backend (stays empty until resolve)
	require.NotNil(t, cfg.Defaults)
	require.Len(t, cfg.Defaults.FallbackProviders, 2)
	assert.Equal(t, "fb-defaults", cfg.Defaults.FallbackProviders[0].Provider)
	assert.Equal(t, LLMBackendNativeGemini, cfg.Defaults.FallbackProviders[0].Backend)
	assert.Equal(t, "fb-defaults-omit", cfg.Defaults.FallbackProviders[1].Provider)
	assert.Empty(t, cfg.Defaults.FallbackProviders[1].Backend)

	chain := cfg.AgentChains["test-chain"]

	// Chain-level: two entries, order preserved
	require.Len(t, chain.FallbackProviders, 2)
	assert.Equal(t, "fb-chain-1", chain.FallbackProviders[0].Provider)
	assert.Equal(t, LLMBackendLangChain, chain.FallbackProviders[0].Backend)
	assert.Equal(t, "fb-chain-2", chain.FallbackProviders[1].Provider)
	assert.Equal(t, LLMBackendNativeGemini, chain.FallbackProviders[1].Backend)

	// Stage-level: single entry
	require.Len(t, chain.Stages[0].FallbackProviders, 1)
	assert.Equal(t, "fb-stage", chain.Stages[0].FallbackProviders[0].Provider)

	// Agent-level: three entries, order preserved
	agentFB := chain.Stages[0].Agents[0].FallbackProviders
	require.Len(t, agentFB, 3)
	assert.Equal(t, "fb-agent-1", agentFB[0].Provider)
	assert.Equal(t, "fb-agent-2", agentFB[1].Provider)
	assert.Equal(t, "fb-agent-3", agentFB[2].Provider)
}

func TestLoadTarsyYAML_FallbackLists(t *testing.T) {
	t.Run("catalog and selectors parse onto Config", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
fallback_lists:
  premium:
    - llm_provider: "fb-opus"
      llm_backend: "langchain"
    - llm_provider: "fb-omit"
  mid:
    - llm_provider: "fb-sonnet"
      llm_backend: "google-native"
  empty: []

defaults:
  llm_provider: "test-provider"
  fallback_list: premium

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    fallback_list: mid
    stages:
      - name: "stage1"
        fallback_list: empty
        agents:
          - name: "test-agent"
            fallback_list: premium
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.Len(t, cfg.FallbackLists, 3)
		require.Len(t, cfg.FallbackLists["premium"], 2)
		assert.Equal(t, "fb-opus", cfg.FallbackLists["premium"][0].Provider)
		assert.Equal(t, LLMBackendLangChain, cfg.FallbackLists["premium"][0].Backend)
		assert.Equal(t, "fb-omit", cfg.FallbackLists["premium"][1].Provider)
		assert.Empty(t, cfg.FallbackLists["premium"][1].Backend)
		require.Len(t, cfg.FallbackLists["mid"], 1)
		assert.Equal(t, "fb-sonnet", cfg.FallbackLists["mid"][0].Provider)
		assert.Equal(t, LLMBackendNativeGemini, cfg.FallbackLists["mid"][0].Backend)
		require.NotNil(t, cfg.FallbackLists["empty"])
		assert.Empty(t, cfg.FallbackLists["empty"])

		require.NotNil(t, cfg.Defaults)
		assert.Equal(t, "premium", cfg.Defaults.FallbackList)

		chain, err := cfg.GetChain("test-chain")
		require.NoError(t, err)
		assert.Equal(t, "mid", chain.FallbackList)
		assert.Equal(t, "empty", chain.Stages[0].FallbackList)
		assert.Equal(t, "premium", chain.Stages[0].Agents[0].FallbackList)
	})

	t.Run("omitted catalog is fine", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		assert.Empty(t, cfg.FallbackLists)
	})

	t.Run("catalog rejects provider key", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
fallback_lists:
  premium:
    - provider: fb-opus
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		_, err := load(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown field "provider" (did you mean "llm_provider"?)`)
	})

	t.Run("defaults.agents rejects backend key", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  llm_provider: "test-provider"
  agents:
    KubernetesAgent:
      llm_provider: google-default
      backend: google-native
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		_, err := load(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown field "backend" (did you mean "llm_backend"?)`)
	})

	t.Run("fallback_providers rejects llm_provider key", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  llm_provider: "test-provider"
  fallback_providers:
    - llm_provider: fb-1
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		_, err := load(context.Background(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown field "llm_provider" (did you mean "provider"?)`)
	})

	t.Run("agents YAML llm_provider is ignored", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  llm_provider: "test-provider"
agents:
  WebResearcher:
    description: "replaced"
    llm_provider: openai-default
    llm_backend: langchain
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)
		agent, err := cfg.GetAgent("WebResearcher")
		require.NoError(t, err)
		assert.Equal(t, "replaced", agent.Description)
		assert.Equal(t, LLMBackendLangChain, agent.LLMBackend)
		assert.Empty(t, agent.LLMProvider,
			"agents: yaml llm_provider must not bind; pairing belongs in defaults.agents")
	})
}

func TestLoadTarsyYAML_FieldSets(t *testing.T) {
	writeLoad := func(t *testing.T, tarsyYAML string) *Config {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))
		cfg, err := load(t.Context(), dir)
		require.NoError(t, err)
		return cfg
	}

	t.Run("omitted catalog is nil with no builtin", func(t *testing.T) {
		cfg := writeLoad(t, `
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		assert.Nil(t, cfg.FieldSets)
		assert.Empty(t, cfg.Defaults.FieldSet)
	})

	t.Run("catalog and selectors load", func(t *testing.T) {
		cfg := writeLoad(t, `
field_sets:
  incident:
    instructions: |
      Values must come from tool output.
    fields:
      - name: services
        description: Causing services.
        required_labels: [action]
      - name: hosts
        description: Affected hosts.
        pattern: '[a-z0-9.-]+'
        max_values: 5

defaults:
  llm_provider: "test-provider"
  field_set: incident

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  quiet-chain:
    alert_types: ["test"]
    field_set: none
    stages:
      - name: "stage1"
        agents:
          - name: "test-agent"
`)
		require.Contains(t, cfg.FieldSets, "incident")
		set := cfg.FieldSets["incident"]
		assert.Equal(t, "Values must come from tool output.", set.Instructions)
		require.Len(t, set.Fields, 2)
		assert.Equal(t, "services", set.Fields[0].Name, "YAML order is kept")
		assert.Equal(t, []string{"action"}, set.Fields[0].RequiredLabels)
		assert.Equal(t, 5, set.Fields[1].EffectiveMaxValues())
		assert.Equal(t, "incident", cfg.Defaults.FieldSet)

		chain, err := cfg.GetChain("quiet-chain")
		require.NoError(t, err)
		assert.Equal(t, FieldSetNone, chain.FieldSet)
		resolved, err := ResolveFieldSet(cfg.FieldSets, cfg.Defaults.FieldSet, chain.FieldSet)
		require.NoError(t, err)
		assert.Nil(t, resolved)
	})
}

func TestInitialize_FieldSetRequiredLabelNotInLabelMap(t *testing.T) {
	configDir := t.TempDir()
	err := os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(`
field_sets:
  incident:
    fields:
      - name: services
        description: Causing services.
        required_labels: [page]
defaults:
  llm_provider: "google-default"
  field_set: incident
agents:
  test-agent:
    mcp_servers: []
agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "stage1"
        agents:
          - name: "test-agent"
`), 0644)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(configDir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644)
	require.NoError(t, err)

	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")

	_, err = Initialize(t.Context(), configDir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "field set validation failed")
	assert.Contains(t, err.Error(), `field_sets.incident field "services" requires label "page", which is not in the chain's label map`)
}

func TestLoadTarsyYAML_LabelMaps(t *testing.T) {
	writeLoad := func(t *testing.T, tarsyYAML string) *Config {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))
		cfg, err := load(t.Context(), dir)
		require.NoError(t, err)
		return cfg
	}

	t.Run("omitted catalog injects builtin", func(t *testing.T) {
		cfg := writeLoad(t, `
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		require.Len(t, cfg.LabelMaps, 1)
		require.Contains(t, cfg.LabelMaps, LabelMapBuiltin)
		assert.False(t, cfg.LabelMaps[LabelMapBuiltin].Multi)
		assert.Equal(t, []string{"watch", "action", "noise"}, labelNames(cfg.LabelMaps[LabelMapBuiltin]))
		assert.Empty(t, cfg.Defaults.LabelMap)
	})

	t.Run("empty catalog injects builtin", func(t *testing.T) {
		cfg := writeLoad(t, `
label_maps: {}
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		require.Len(t, cfg.LabelMaps, 1)
		require.Contains(t, cfg.LabelMaps, LabelMapBuiltin)
		assert.Equal(t, []string{"watch", "action", "noise"}, labelNames(cfg.LabelMaps[LabelMapBuiltin]))
	})

	t.Run("custom map plus injected builtin", func(t *testing.T) {
		cfg := writeLoad(t, `
label_maps:
  ops-attention:
    instructions: |
      Prefer Classification from the analysis.
    labels:
      - label: monitor
        description: No intervention now.
      - label: page
        description: Page the on-call.
      - label: false_positive
        description: Close with no action.

defaults:
  llm_provider: "test-provider"
  label_map: ops-attention

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    label_map: builtin
    stages:
      - name: "stage1"
        agents:
          - name: "test-agent"
`)
		require.Len(t, cfg.LabelMaps, 2)
		require.Contains(t, cfg.LabelMaps, LabelMapBuiltin)
		require.Contains(t, cfg.LabelMaps, "ops-attention")
		assert.False(t, cfg.LabelMaps["ops-attention"].Multi)
		assert.Equal(t, []string{"monitor", "page", "false_positive"}, labelNames(cfg.LabelMaps["ops-attention"]))
		assert.Equal(t, "ops-attention", cfg.Defaults.LabelMap)
		chain, err := cfg.GetChain("test-chain")
		require.NoError(t, err)
		assert.Equal(t, LabelMapBuiltin, chain.LabelMap)

		resolved, err := ResolveLabelMap(cfg.LabelMaps, cfg.Defaults.LabelMap, chain.LabelMap)
		require.NoError(t, err)
		assert.Equal(t, []string{"watch", "action", "noise"}, labelNames(resolved))
	})

	t.Run("multi omitted defaults false and order preserved", func(t *testing.T) {
		cfg := writeLoad(t, `
label_maps:
  ops-tags:
    labels:
      - label: zebra
        description: last alphabetically
      - label: apple
        description: first alphabetically
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		m := cfg.LabelMaps["ops-tags"]
		assert.False(t, m.Multi)
		assert.Equal(t, []string{"zebra", "apple"}, labelNames(m))
	})

	t.Run("multi true", func(t *testing.T) {
		cfg := writeLoad(t, `
label_maps:
  ops-tags:
    multi: true
    labels:
      - label: watch
        description: Look again.
      - label: page
        description: Intervene.
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		assert.True(t, cfg.LabelMaps["ops-tags"].Multi)
	})

	t.Run("YAML builtin is full replace and warns", func(t *testing.T) {
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		t.Cleanup(func() { slog.SetDefault(old) })

		cfg := writeLoad(t, `
label_maps:
  builtin:
    instructions: Custom only.
    labels:
      - label: monitor
        description: Look
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		m := cfg.LabelMaps[LabelMapBuiltin]
		assert.Equal(t, "Custom only.", m.Instructions)
		assert.Equal(t, []string{"monitor"}, labelNames(m))
		assert.NotContains(t, m.Instructions, "prefer watch over action")
		assert.Contains(t, buf.String(), "label_maps.builtin in YAML fully replaces the built-in watch/action/noise map")
	})

	t.Run("YAML builtin without instructions is empty not Go essay", func(t *testing.T) {
		cfg := writeLoad(t, `
label_maps:
  builtin:
    labels:
      - label: monitor
        description: Look
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`)
		m := cfg.LabelMaps[LabelMapBuiltin]
		assert.Empty(t, m.Instructions)
		assert.Equal(t, []string{"monitor"}, labelNames(m))
	})

	t.Run("rejects name instead of label", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
label_maps:
  ops:
    labels:
      - name: page
        description: Page the on-call.
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains: {}
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		_, err := load(t.Context(), dir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `unknown field "name" (did you mean "label"?)`)
	})
}

func TestLoadAppliesScoringEnabledDefault(t *testing.T) {
	t.Run("defaults.scoring.enabled injects scoring config for chains without it", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  scoring:
    enabled: true

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  chain-no-scoring:
    alert_types: ["test"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
  chain-explicit-scoring:
    alert_types: ["test2"]
    scoring:
      enabled: true
      llm_provider: "custom-provider"
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		// Chain without scoring: should get scoring injected
		noScoring, err := cfg.GetChain("chain-no-scoring")
		require.NoError(t, err)
		require.NotNil(t, noScoring.Scoring)
		assert.True(t, noScoring.Scoring.Enabled)
		assert.Empty(t, noScoring.Scoring.LLMProvider, "injected scoring should not override provider")

		// Chain with explicit scoring: should keep its own config
		explicit, err := cfg.GetChain("chain-explicit-scoring")
		require.NoError(t, err)
		require.NotNil(t, explicit.Scoring)
		assert.True(t, explicit.Scoring.Enabled)
		assert.Equal(t, "custom-provider", explicit.Scoring.LLMProvider)
	})

	t.Run("defaults.scoring.enabled false does not inject scoring", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  scoring:
    enabled: false

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  chain-no-scoring:
    alert_types: ["test"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		chain, err := cfg.GetChain("chain-no-scoring")
		require.NoError(t, err)
		assert.Nil(t, chain.Scoring, "scoring should not be injected when scoring.enabled is false")
	})

	t.Run("explicit scoring block is not overridden by default", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  scoring:
    enabled: true

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  chain-explicit-disabled:
    alert_types: ["test"]
    scoring:
      enabled: false
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		chain, err := cfg.GetChain("chain-explicit-disabled")
		require.NoError(t, err)
		require.NotNil(t, chain.Scoring)
		assert.False(t, chain.Scoring.Enabled, "explicit scoring.enabled=false should not be overridden by default")
	})

	t.Run("omitted defaults.scoring does not inject scoring", func(t *testing.T) {
		dir := setupTestConfigDir(t)

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		assert.Nil(t, cfg.Defaults.Scoring)
	})

	t.Run("defaults.scoring with llm_provider is parsed", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  scoring:
    enabled: true
    llm_provider: "gemini-3-flash"
    llm_backend: "google-native"

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.Defaults.Scoring)
		assert.True(t, cfg.Defaults.Scoring.Enabled)
		assert.Equal(t, "gemini-3-flash", cfg.Defaults.Scoring.LLMProvider)
		assert.Equal(t, LLMBackendNativeGemini, cfg.Defaults.Scoring.LLMBackend)
	})

	t.Run("defaults.agents and job knobs are parsed", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
fallback_lists:
  mid:
    - llm_provider: gemini-3-flash
  google-native:
    - llm_provider: google-default
      llm_backend: google-native

defaults:
  llm_provider: "vertexai-claude-opus"
  fallback_list: mid
  compose:
    llm_provider: vertexai-claude-sonnet
    llm_backend: langchain
    fallback_list: mid
  executive_summary:
    llm_provider: vertexai-claude-sonnet
    llm_backend: langchain
    fallback_list: mid
  summarization:
    llm_provider: google-default
    llm_backend: google-native
    fallback_list: google-native
  agents:
    WebResearcher:
      llm_provider: google-default
      llm_backend: google-native
      fallback_list: google-native
    ChatAgent:
      fallback_list: mid

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    compose:
      fallback_list: mid
    executive_summary:
      fallback_list: mid
    chat:
      enabled: true
      agent: ChatAgent
      fallback_list: mid
    scoring:
      enabled: true
      fallback_list: mid
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
            sub_agents:
              - name: WebResearcher
                fallback_list: google-native
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(context.Background(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.Defaults.Agents)
		wr := cfg.Defaults.Agents["WebResearcher"]
		assert.Equal(t, "google-default", wr.LLMProvider)
		assert.Equal(t, LLMBackendNativeGemini, wr.LLMBackend)
		assert.Equal(t, "google-native", wr.FallbackList)
		assert.Equal(t, "mid", cfg.Defaults.Agents["ChatAgent"].FallbackList)

		require.NotNil(t, cfg.Defaults.Compose)
		assert.Equal(t, "vertexai-claude-sonnet", cfg.Defaults.Compose.LLMProvider)
		assert.Equal(t, LLMBackendLangChain, cfg.Defaults.Compose.LLMBackend)
		assert.Equal(t, "mid", cfg.Defaults.Compose.FallbackList)
		assert.False(t, cfg.Defaults.Compose.fromDeprecated)
		require.NotNil(t, cfg.Defaults.ExecutiveSummary)
		assert.Equal(t, "vertexai-claude-sonnet", cfg.Defaults.ExecutiveSummary.LLMProvider)
		assert.Equal(t, LLMBackendLangChain, cfg.Defaults.ExecutiveSummary.LLMBackend)
		assert.Equal(t, "mid", cfg.Defaults.ExecutiveSummary.FallbackList)
		assert.False(t, cfg.Defaults.ExecutiveSummary.fromDeprecated)
		require.NotNil(t, cfg.Defaults.Summarization)
		assert.Equal(t, "google-native", cfg.Defaults.Summarization.FallbackList)

		chain, err := cfg.GetChain("test-chain")
		require.NoError(t, err)
		require.NotNil(t, chain.Compose)
		assert.Equal(t, "mid", chain.Compose.FallbackList)
		assert.False(t, chain.Compose.fromDeprecated)
		require.NotNil(t, chain.ExecutiveSummary)
		assert.Equal(t, "mid", chain.ExecutiveSummary.FallbackList)
		assert.False(t, chain.ExecutiveSummary.fromDeprecated)
		require.NotNil(t, chain.Chat)
		assert.Equal(t, "mid", chain.Chat.FallbackList)
		require.NotNil(t, chain.Scoring)
		assert.Equal(t, "mid", chain.Scoring.FallbackList)
		require.Len(t, chain.Stages[0].Agents[0].SubAgents, 1)
		assert.Equal(t, "google-native", chain.Stages[0].Agents[0].SubAgents[0].FallbackList)
	})

	t.Run("deprecated compose_* and executive_summary_* keys still load", func(t *testing.T) {
		dir := t.TempDir()
		tarsyYAML := `
defaults:
  llm_provider: "test-provider"
  compose_provider: claude-sonnet
  compose_backend: langchain
  compose_fallback_list: mid
  executive_summary_provider: google-default
  executive_summary_backend: google-native
  executive_summary_fallback_list: google-native

agents:
  test-agent:
    mcp_servers: []

agent_chains:
  test-chain:
    alert_types: ["test"]
    compose_provider: google-default
    executive_summary_fallback_list: mid
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tarsyYAML), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

		cfg, err := load(t.Context(), dir)
		require.NoError(t, err)

		require.NotNil(t, cfg.Defaults.Compose)
		assert.Equal(t, "claude-sonnet", cfg.Defaults.Compose.LLMProvider)
		assert.Equal(t, LLMBackendLangChain, cfg.Defaults.Compose.LLMBackend)
		assert.Equal(t, "mid", cfg.Defaults.Compose.FallbackList)
		assert.True(t, cfg.Defaults.Compose.fromDeprecated)
		require.NotNil(t, cfg.Defaults.ExecutiveSummary)
		assert.Equal(t, "google-default", cfg.Defaults.ExecutiveSummary.LLMProvider)
		assert.Equal(t, LLMBackendNativeGemini, cfg.Defaults.ExecutiveSummary.LLMBackend)
		assert.Equal(t, "google-native", cfg.Defaults.ExecutiveSummary.FallbackList)
		assert.True(t, cfg.Defaults.ExecutiveSummary.fromDeprecated)

		chain, err := cfg.GetChain("test-chain")
		require.NoError(t, err)
		require.NotNil(t, chain.Compose)
		assert.Equal(t, "google-default", chain.Compose.LLMProvider)
		assert.True(t, chain.Compose.fromDeprecated)
		require.NotNil(t, chain.ExecutiveSummary)
		assert.Equal(t, "mid", chain.ExecutiveSummary.FallbackList)
		assert.True(t, chain.ExecutiveSummary.fromDeprecated)
	})

	t.Run("mixing nested job blocks and deprecated keys fails load", func(t *testing.T) {
		const composeMix = "cannot set both compose and compose_provider / compose_backend / compose_fallback_list"
		const execMix = "cannot set both executive_summary and executive_summary_provider / executive_summary_backend / executive_summary_fallback_list"

		minimalAgents := `
agents:
  test-agent:
    mcp_servers: []
agent_chains:
  test-chain:
    alert_types: ["test"]
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`

		tests := []struct {
			name      string
			tarsyYAML string
			wantErr   string
		}{
			{
				name: "defaults compose",
				tarsyYAML: `
defaults:
  llm_provider: "test-provider"
  compose:
    llm_provider: claude-sonnet
  compose_provider: google-default
` + minimalAgents,
				wantErr: composeMix,
			},
			{
				name: "defaults executive_summary",
				tarsyYAML: `
defaults:
  llm_provider: "test-provider"
  executive_summary:
    fallback_list: mid
  executive_summary_fallback_list: premium
` + minimalAgents,
				wantErr: execMix,
			},
			{
				name: "chain compose",
				tarsyYAML: `
defaults:
  llm_provider: "test-provider"
agents:
  test-agent:
    mcp_servers: []
agent_chains:
  test-chain:
    alert_types: ["test"]
    compose:
      llm_provider: claude-sonnet
    compose_provider: google-default
    stages:
      - name: "s1"
        agents:
          - name: "test-agent"
`,
				wantErr: composeMix,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "tarsy.yaml"), []byte(tt.tarsyYAML), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "llm-providers.yaml"), []byte("llm_providers: {}\n"), 0644))

				_, err := load(t.Context(), dir)
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrInvalidYAML)
				assert.Contains(t, err.Error(), tt.wantErr)
			})
		}
	})
}

func TestLoadTarsyYAML_SkillFields(t *testing.T) {
	configDir := t.TempDir()

	config := `
agents:
  all-skills-agent:
    description: "Uses all skills (default)"
    mcp_servers: []
  restricted-agent:
    description: "Only certain skills"
    mcp_servers: []
    skills:
      - "k8s-basics"
      - "networking"
    required_skills:
      - "k8s-basics"
  no-skills-agent:
    description: "Skills disabled"
    mcp_servers: []
    skills: []

mcp_servers: {}
agent_chains: {}
`
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "tarsy.yaml"), []byte(config), 0o644))

	loader := &configLoader{configDir: configDir}
	cfg, err := loader.loadTarsyYAML()
	require.NoError(t, err)

	// nil Skills = all skills available
	assert.Nil(t, cfg.Agents["all-skills-agent"].Skills)
	assert.Nil(t, cfg.Agents["all-skills-agent"].RequiredSkills)

	// explicit allowlist + required
	require.NotNil(t, cfg.Agents["restricted-agent"].Skills)
	assert.Equal(t, []string{"k8s-basics", "networking"}, *cfg.Agents["restricted-agent"].Skills)
	assert.Equal(t, []string{"k8s-basics"}, cfg.Agents["restricted-agent"].RequiredSkills)

	// empty slice = opt-out
	require.NotNil(t, cfg.Agents["no-skills-agent"].Skills)
	assert.Empty(t, *cfg.Agents["no-skills-agent"].Skills)
}

func TestInitializeWithSkillsDirectory(t *testing.T) {
	configDir := setupTestConfigDir(t)

	// Add a skills directory with one skill
	skillDir := filepath.Join(configDir, "skills", "test-skill")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(
		"---\nname: test-skill\ndescription: A test skill\n---\n# Test\nContent here.",
	), 0o644))

	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("XAI_API_KEY", "test-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "us-central1")
	t.Setenv("KUBECONFIG", "/test/kubeconfig")

	cfg, err := Initialize(context.Background(), configDir)
	require.NoError(t, err)

	require.NotNil(t, cfg.SkillRegistry)
	assert.Equal(t, 1, cfg.SkillRegistry.Len())
	assert.True(t, cfg.SkillRegistry.Has("test-skill"))

	skill, err := cfg.SkillRegistry.Get("test-skill")
	require.NoError(t, err)
	assert.Equal(t, "A test skill", skill.Description)
	assert.Contains(t, skill.Body, "Content here.")

	stats := cfg.Stats()
	assert.Equal(t, 1, stats.Skills)
}
