# TARSy Configuration

This directory contains configuration files for TARSy's configuration system.

## Quick Start

### Quickstart (recommended for first-time setup)

`make setup` automatically creates `tarsy.yaml` and `llm-providers.yaml` from quickstart
templates if they don't exist yet. Just add your API key:

```bash
make setup
cp deploy/config/.env.example deploy/config/.env
# Edit .env: set GOOGLE_API_KEY and KUBECONFIG
make dev
```

### Full configuration

For advanced setups with custom agents, chains, MCP servers, and LLM providers,
replace the quickstart configs with the full examples:

```bash
cp deploy/config/tarsy.yaml.example deploy/config/tarsy.yaml
cp deploy/config/llm-providers.yaml.example deploy/config/llm-providers.yaml
# Edit both files for your environment
```

## File Descriptions

### Configuration Files (User-Created)

These files are **gitignored** and contain your actual configuration:

- **`tarsy.yaml`** - Main configuration (agents, chains, MCP servers, defaults)
- **`llm-providers.yaml`** - LLM provider configurations
- **`skills/`** - Agent skill definitions (see [Agent Skills](#agent-skills))
- **`.env`** - Environment variables and secrets
- **`oauth2-proxy.cfg`** - Generated OAuth2 proxy configuration (if using auth)

### Template Files (Tracked in Git)

These files are **tracked in git** and serve as templates:

- **`tarsy.yaml.quickstart`** - Minimal config using built-in defaults (recommended for first-time setup)
- **`tarsy.yaml.example`** - Full reference with all options documented
- **`llm-providers.yaml.quickstart`** - Empty providers (built-in Gemini providers are sufficient)
- **`llm-providers.yaml.example`** - Full reference with OpenAI, Vertex AI, and other providers
- **`.env.example`** - Example environment variables
- **`oauth2-proxy.cfg.template`** - OAuth2 proxy template (uses `{{VAR}}` placeholders)
- **`README.md`** - This file

## Configuration File Format

### tarsy.yaml

Main configuration file containing:

- **`system:`** - Infrastructure settings (GitHub, runbooks, Slack, retention, **cost estimation**, **prompt caching**)
- **`fallback_lists:`** - Named reusable LLM fallback catalogs (selected via `fallback_list`)
- **`label_maps:`** - Named session-label catalogs (selected via last-non-empty `defaults.label_map` / `chain.label_map`; all empty → `builtin`)
- **`field_sets:`** - Named session-field catalogs (selected via last-non-empty `defaults.field_set` / `chain.field_set`; all empty or `none` → no extraction)
- **`defaults:`** - System-wide default values
- **`mcp_servers:`** - MCP server configurations
- **`agents:`** - Custom agent definitions (or overrides), including optional `skills` and `required_skills`
- **`agent_chains:`** - Multi-stage agent chain definitions

LLM usage cost estimation (`system.cost_estimation`) is enabled by default. See [Session Usage Cost](../../docs/session-usage-cost.md), [ADR-0020](../../docs/adr/0020-session-usage-cost.md), and [ADR-0023](../../docs/adr/0023-cost-promotions.md) for overrides, promotions, catalog/snapshot behavior, and estimate caveats.

Provider prompt caching (`system.prompt_caching`) is enabled by default. When on, looping investigation-style agents send Claude `cache_control` / GPT-5.6+ OpenAI implicit cache options. Setting `enabled: false` is a GitOps kill switch and does **not** disable Gemini implicit caching. See [ADR-0026: Prompt Caching](../../docs/adr/0026-prompt-caching.md).

Named LLM fallback lists (`fallback_lists` + `fallback_list`) let each job bind a cost/quality preference instead of sharing one global walk. Deprecated inline `fallback_providers` still loads. See [ADR-0030: Named Fallback Lists](../../docs/adr/0030-named-fallback-lists.md).

Session labels (`label_maps` + `label_map`) are a closed list of tags the executive-summary LLM copies from the investigation. Zero YAML injects a reserved `builtin` map (`watch` / `action` / `noise`, exclusive). YAML `label_maps.builtin` fully replaces that map (no merge). `defaults.label_map` and `chain.label_map` are last-non-empty selectors: an empty `chain.label_map` inherits the preceding non-empty selector; `builtin` is the default only when all selectors are empty. `label_map: builtin` is an explicit opt-back, not the same as empty. They are not knobs on the `executive_summary` job block. `multi: false` (default) allows at most one label; `multi: true` allows a unique subset. See [ADR-0031: Session Labels](../../docs/adr/0031-session-labels.md).

```yaml
label_maps:
  oncall:
    # multi omitted → false (at most one label, or none)
    instructions: |
      Prefer Classification and Recommended Action from the analysis.
    labels:
      - label: monitor
        description: |
          MONITOR. No intervention now; look again if it persists.
      - label: page
        description: |
          PAGE. A human must intervene on the affected system now.
      - label: false_positive
        description: |
          Close with no action. Detector was wrong or the event is expected.

  ops-tags:
    multi: true
    labels:
      - label: watch
        description: Subject still looks off; look again if it persists.
      - label: page
        description: Page the on-call; human intervention needed now.
      - label: modify_detection_rules
        description: Detection should be tuned; does not imply paging.

defaults:
  label_map: oncall   # optional; omit or builtin → catalog["builtin"]

agent_chains:
  kubernetes-investigation:
    label_map: oncall          # optional; last non-empty wins
  argocd-investigation:
    label_map: builtin         # opt back to builtin when defaults is custom
```

Session fields (`field_sets` + `field_set`) are named lists of short strings (for example `hosts`, `services`) that TARSy copies from the final analysis and returns as `fields` on `GET /api/v1/sessions/:id/status`, next to `labels`. When a set is active, the exec-summary stage makes one extra LLM call (fresh conversation, no tools) with the final analysis, the original alert, and the parsed labels. The answer is one JSON object validated in Go (known field names, optional RE2 `pattern` as a full match, at most `max_values` values, 256 characters per value). An invalid answer gets one reminder; if it is still invalid, `fields` is `null` and `tarsy_session_fields_parse_failures_total{chain}` increments. The session status and labels are never affected. A field with `required_labels` is offered only when the session has one of those labels; when no field applies there is no extra call and `fields` is `{}`. There is no builtin set and `none` is a reserved selector. See [Session Fields design](../../docs/proposals/session-fields-design.md).

```yaml
field_sets:
  incident:
    instructions: |            # optional
      Values must come from tool output cited in the analysis.
    fields:
      - name: hosts
        description: Hostnames of the machines the analysis identifies as affected.
        pattern: '^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$'   # optional, RE2, full match
        max_values: 5                                   # optional, default 10, max 100
      - name: services
        description: Names of the services the analysis identifies as the cause.
        required_labels: [action]                       # optional

defaults:
  field_set: incident          # optional

agent_chains:
  noisy-chain:
    field_set: none            # no extraction for this chain
```

```yaml
fallback_lists:
  mid:
    - llm_provider: "gemini-3.1-pro"
      llm_backend: "google-native"
    - llm_provider: "google-default"
      llm_backend: "google-native"

defaults:
  llm_provider: "google-default"
  llm_backend: "google-native"  # sibling of llm_provider; omit → langchain
  # A named llm_provider (chain, stage-agent, chat, scoring, synthesis, …)
  # without a sibling llm_backend on that same node resolves to langchain.
  # google-native must be written next to the provider; it is not inherited.
  fallback_list: mid            # named catalog entry; prefer this over inline lists
  # Mid-tier model for compose (amended report after action).
  # Resolution: chain.compose → defaults.compose →
  # chain.llm_provider → defaults.llm_provider.
  # chain.llm_provider does not override defaults.compose.
  # Same nested shape for executive_summary. Omitted llm_backend → langchain.
  # Deprecated aliases: compose_provider / compose_backend / compose_fallback_list
  # (and the executive_summary_* equivalents). Mixing nested + deprecated keys
  # on the same node is a load-time error.
  compose:
    llm_provider: "google-default"
    llm_backend: "langchain"
    fallback_list: mid
  # executive_summary:
  #   llm_provider: "google-default"
  #   llm_backend: "langchain"
  #   fallback_list: mid
  max_iterations: 40
  # Deprecated: inline fallback_providers still loads (startup warning) on
  # defaults / chain / stage / stage-agent when fallback_list is unset.
  # Mixing fallback_list and fallback_providers on the same node is a load error.
  # Optional: summarize large MCP results (and search_past_sessions) with a
  # cheaper named provider. Unset keeps the calling agent's model.
  # Omit llm_backend to use langchain. On summarization LLM error, TARSy
  # walks defaults.summarization.fallback_list when set, otherwise the
  # calling agent's effective list, locally before MCP fail-open /
  # session-search fail-closed (investigator model unchanged). Empty list:
  # no walk.
  # summarization:
  #   llm_provider: "google-default"
  #   llm_backend: "google-native"
  #   fallback_list: mid
  # Global pair + list for any registered agent (builtins, ChatAgent, custom).
  # Does not replace agents: identity. Chain/stage/ref overrides when set.
  # agents:
  #   WebResearcher:
  #     fallback_list: mid

mcp_servers:
  kubernetes-server:
    transport:
      type: "stdio"
      command: "npx"
      args: ["kubernetes-mcp-server"]
    # Optional overlay: this server's dumps use a different summarization model.
    # MCP overlays replace the whole server block — restate enablement/thresholds.
    # summarization:
    #   enabled: true
    #   size_threshold_tokens: 5000
    #   summary_max_token_limit: 1000
    #   llm_provider: "vertexai-claude-opus"
    #   llm_backend: "langchain"

agents:
  custom-agent:
    mcp_servers: ["kubernetes-server"]
    custom_instructions: "..."

agent_chains:
  my-chain:
    alert_types: ["MyAlert"]
    # compose:
    #   fallback_list: mid
    # executive_summary:
    #   llm_provider: "google-default"
    stages:
      - name: "investigation"
        agents:
          - name: "custom-agent"
```

### llm-providers.yaml

LLM provider configurations:

```yaml
llm_providers:
  gemini-2.5-flash:
    type: google
    model: gemini-2.5-flash
    api_key_env: GOOGLE_API_KEY
    native_tools:
      google_search: true
```

`reasoning_effort` is optional. Well-known levels are `low`, `medium`, `high`, `xhigh`, and `max`. Any other non-empty token is forwarded as written: no trimming and no case-folding. A whitespace-only value fails startup. A missing key is omitted.

When the field is omitted, current models are sent `high`: GPT 5.6 and newer (not IDs containing `-chat` or `-main`), Grok 4.6 and newer, Gemini 3.8 and newer (not IDs containing `image`), and Claude 4.8 and newer, including generation 5 and 5.5. Older models keep today's payload.

Startup logs one warning per provider and still boots when the configured value is outside the well-known five. With no custom `base_url`, it also warns when the model ID is recognized and the value is outside that model's documented set:

| Models | Documented levels |
|--------|-------------------|
| GPT 5.6+, excluding `-chat` and `-main` | `low`, `medium`, `high`, `xhigh`, `max` |
| Grok 4.6+ | `low`, `medium`, `high`, `xhigh` |
| Gemini 3.8+, excluding `image` | `low`, `medium`, `high`. `xhigh` is also documented for Gemini 4 Neon and Hydrogen |
| Claude 4.8+ | `low`, `medium`, `high`, `max`. `xhigh` is also documented for Opus 4.8+ and generation 5, including 5.5 |

A custom `base_url` skips the documented-set warning. A recognized model below its floor, a GPT ID containing `-chat` or `-main`, or a Gemini ID containing `image` has no documented set, so any configured value warns. Eligible built-in providers set `max` for GPT 5.6+, `xhigh` for Claude 4.8+, and `high` for Grok 4.6+ and Gemini 3.8+. Built-ins below the floor leave the field unset.

The value sent on a call is stored on that agent execution and on each LLM interaction. Session detail shows it on every stage execution, including the original effort after a provider fallback. The dashboard appends a stored effort to the model label as `model (effort)` on those executions, in the trace view, and on the Usage page. A call that sent no effort, and a row written before the column existed, stays unlabeled.

### .env

Environment variables:

```bash
# LLM API Keys
GOOGLE_API_KEY=your-api-key

# Database
DB_HOST=localhost
DB_PORT=5432
DB_USER=tarsy
DB_PASSWORD=password
DB_NAME=tarsy

# Service
HTTP_PORT=8080
GRPC_ADDR=localhost:50051
```

## Environment Variable Interpolation

Both `tarsy.yaml` and `llm-providers.yaml` support environment variable interpolation using Go templates:

- **Syntax**: `{{.VAR_NAME}}` (Go template syntax)
- **Example**: `api_key: {{.GOOGLE_API_KEY}}`
- **Important**: Literal `$` characters (passwords, regexes, etc.) are preserved as-is
- **Missing variables**: Expand to empty string (validation will catch required fields)

## Built-in Configuration

TARSy includes built-in configurations that work out-of-the-box:

### Built-in Agents

- **KubernetesAgent** - Kubernetes troubleshooting
- **ChatAgent** - Follow-up conversations (used when `chain.chat.agent` is omitted)
- **SynthesisAgent** - Synthesizes parallel investigations

### Follow-up chat

Chat is on by default. Omit the `chat:` block entirely, or include it with only the overrides you need (`llm_provider`, `sub_agents`, `mcp_servers`, …).

```yaml
agent_chains:
  my-chain:
    chat:
      llm_provider: google-default
      sub_agents: [KubernetesAgent, WebResearcher]
```

- **`enabled`** — omit or `true` means on; `false` disables chat for that chain
- **`agent`** — omit to use built-in `ChatAgent`; otherwise any registered agent
- MCP tools — union of investigation-stage servers unless `chat.mcp_servers` is set
- **`sub_agents`** — `chat.sub_agents` overrides `chain.sub_agents`. Stage-agent `sub_agents` lists do not apply to chat

### Post-investigation agents

Optional. A chain's `post_investigation:` entries run after automatic scoring completes. Scoring must be enabled for that chain; an API re-score does not start them. Each entry names an agent, an optional gate (`min_score`, `labels_any`, `labels_none`), and can override that agent's MCP servers. TARSy supplies the mechanism. What the agent does is `custom_instructions` plus those servers. See [ADR-0035: Post-Investigation Agents](../../docs/adr/0035-post-investigation-agents.md) and the commented example in `tarsy.yaml.example`.

```yaml
agent_chains:
  my-chain:
    scoring:
      enabled: true
    post_investigation:
      - name: detection-tuning
        agent: DetectionTuningProposer
        min_score: 60
        labels_any: [action, noise]
```

`type: post_investigation` on the agent is optional when the agent is only referenced from this block. An agent with that type cannot be used in stages, chat, scoring, or `sub_agents`. Chain-level `mcp_servers` and `sub_agents` are not inherited. A gate miss creates no stage; session detail shows it as Skipped.

### Built-in MCP Servers

- **kubernetes-server** - Kubernetes MCP server (stdio transport)

### Built-in LLM Providers

- **google-default** - Gemini 4 Hydrogen
- **gemini-4-argon** - Gemini 4 Argon
- **gemini-4-carbon** - Gemini 4 Carbon
- **gemini-4-hydrogen** - Gemini 4 Hydrogen
- **gemini-4-neon** - Gemini 4 Neon
- **openai-default** - GPT-6.1 Sol
- **gpt-5.6**, **gpt-5.6-sol**, **gpt-5.6-terra**, **gpt-5.6-luna** - GPT-5.6 family
- **gpt-6.2-sol** - GPT-6.2 Sol
- **gpt-6.1-sol** - GPT-6.1 Sol
- **gpt-6.1-terra** - GPT-6.1 Terra
- **gpt-6-astra** - GPT-6 Astra
- **gpt-6-sol**, **gpt-6-luna** - GPT-6 family
- **gpt-5.2** - previous generation (OpenAI recommends GPT-5.6)
- **anthropic-default** - Claude Sonnet 5
- **claude-opus-5-5** - Claude Opus 5.5
- **claude-sonnet-5-5** - Claude Sonnet 5.5
- **xai-default**, **grok-4.7** - Grok 4.7
- **grok-4.6** - previous Grok generation
- **vertexai-default** - Claude Sonnet 5 on Vertex AI

### Built-in Chains

- **kubernetes** - Single-stage Kubernetes analysis

You can override any built-in configuration by defining the same name/ID in your YAML files.

## Agent Skills

Agent Skills provide modular, reusable domain knowledge that agents can load on-demand during investigations. Skills follow the industry-standard `SKILL.md` format.

### Directory Layouts

Two skill directory layouts are supported. Both use the same SKILL.md format (YAML frontmatter + Markdown body).

**Directory layout** (default — local dev, Podman):

```
deploy/config/skills/
├── pod-troubleshooting/
│   └── SKILL.md
├── resource-management/
│   └── SKILL.md
└── networking-diagnostics/
    └── SKILL.md
```

**Flat file layout** (Kubernetes/OpenShift ConfigMap mounts):

```
/app/config/skills/
├── pod-troubleshooting      (regular file containing SKILL.md content)
├── resource-management
└── networking-diagnostics
```

When a Kubernetes ConfigMap is mounted as a volume, each key becomes a flat file rather than a subdirectory. The skill loader supports both layouts, so skills work identically across local dev, Podman, and OpenShift deployments. Dotfiles (e.g. `..data`) created by Kubernetes ConfigMap mounts are ignored.

### SKILL.md Format

Each `SKILL.md` has YAML frontmatter (name, description) and a Markdown body:

```markdown
---
name: pod-troubleshooting
description: >
  Kubernetes pod troubleshooting procedures: crash loops, OOMKills,
  image pull errors, and readiness probe failures.
---

## Pod Troubleshooting Guide
- Check pod events for crash reasons
- Inspect container logs for error patterns
...
```

### Agent Skill Configuration

By default, **all discovered skills are available to all agents**. Use optional fields to customize:

```yaml
agents:
  # No skill fields → sees all skills (default)
  KubernetesAgent:
    mcp_servers: [kubernetes-server]

  # Explicit allowlist → sees only these skills
  NetworkAgent:
    skills: [networking-diagnostics, pod-troubleshooting]
    mcp_servers: [kubernetes-server]

  # Required skills → injected into system prompt (always present)
  InfraAgent:
    required_skills: [pod-troubleshooting]
    skills: [pod-troubleshooting, resource-management, networking-diagnostics]
    mcp_servers: [kubernetes-server]

  # Empty list → no skills (disables skill loading)
  SimpleAgent:
    skills: []
```

- **`skills`** — Optional allowlist. `nil` (omitted) = all skills available. `[]` = no skills. `[a, b]` = only these.
- **`required_skills`** — Skills injected directly into the system prompt. Excluded from the on-demand catalog.

Skills are loaded at startup from `<configDir>/skills/` (both directory and flat file layouts). If no `skills/` directory exists, the skill system is inactive. For detailed design, see [ADR-0012: Agent Skills](../../docs/adr/0012-agent-skills.md).

## Configuration Override Priority

Configuration values are resolved in this order (highest priority first):

1. **Per-Interaction API Overrides** - Runtime overrides via API
2. **Environment Variables** - `${VAR}` expanded at startup
3. **Component Configuration** - Your YAML files (agents, chains, etc.)
4. **System Defaults** - `defaults:` section in tarsy.yaml
5. **Built-in Defaults** - Go code built-in values

Example:
```yaml
# Built-in: max_iterations = 40 (Go code)
defaults:
  max_iterations: 25  # Override to 25

agent_chains:
  my-chain:
    max_iterations: 15  # Chain-level: 15
    stages:
      - name: "stage1"
        agents:
          - name: "MyAgent"
            max_iterations: 10  # Agent-level: 10 (highest priority)
            sub_agents: [WebResearcher, GeneralWorker]  # Implicit orchestration
```

Effective max_iterations for this agent: **10** (agent-level wins)

Provider and backend are a pair at each YAML node. Setting `llm_provider` without a sibling `llm_backend` uses `langchain` (not `defaults.llm_backend`). Write `llm_backend: google-native` on the same node when you want the Gemini native SDK.

When `sub_agents` are configured at the stage-agent level (or inherited from stage/chain), the agent automatically gains orchestration tools (`dispatch_agent`, `cancel_agent`, `list_agents`) and orchestrator prompt sections. No special agent type is needed. Stage-level `required_skills` and `skills` can also be set — they are **additive** (merged with agent-definition skills).

`defaults.orchestrator.agent_timeout` is optional. Omit it so each sub-agent uses remaining session/chat time. If set, the cap is `min(configured, remaining parent)`. There is no built-in 7-minute (or 300s) agent timeout; unused `max_budget` is not a config key. See [ADR-0029](../../docs/adr/0029-sub-agent-execution-limits.md).

## Deployment

For step-by-step deployment instructions (host dev, container dev, OpenShift), see [deploy/README.md](../README.md).

## Configuration Validation

TARSy validates all configuration on startup with clear error messages:

```
✗ Configuration loading failed:
chain validation failed: chain 'my-chain' stage 1: agent 'invalid-agent' not found
```

Validation checks:
- Required fields present
- Cross-references valid (chains → agents, agents → MCP servers, etc.)
- Skill references valid (agent `skills` and `required_skills` exist in SkillRegistry)
- Fallback providers valid (provider exists, backend valid, credentials set)
- Value ranges correct
- Environment variables set

## Troubleshooting

### Configuration not found

```
Error: failed to load tarsy.yaml: configuration file not found
```

**Solution**: Copy the quickstart template or the full example:
```bash
cp deploy/config/tarsy.yaml.quickstart deploy/config/tarsy.yaml
# or for full reference: cp deploy/config/tarsy.yaml.example deploy/config/tarsy.yaml
```

### Missing environment variable

```
Error: LLM provider validation failed: llm_provider 'google-default': environment variable GOOGLE_API_KEY is not set
```

**Solution**: Set the variable in `.env` file

### Invalid reference

```
Error: chain validation failed: chain 'my-chain' stage 0: agent 'unknown-agent' not found
```

**Solution**: Check agent name spelling or define the agent in `tarsy.yaml`

### YAML syntax error

```
Error: failed to parse tarsy.yaml: invalid YAML syntax
```

**Solution**: Check YAML indentation and syntax (use a YAML validator)

## Support

For issues or questions:
1. Check the design document for detailed explanations
2. Review example files for correct syntax
3. Validate YAML files using online YAML validators
4. Check logs for detailed error messages
