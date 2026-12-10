# TARSy - High-Level Architecture Overview

> **For detailed technical implementation**: See [Functional Areas Design Document](functional-areas-design.md)

## What is TARSy?

TARSy is an **AI-powered incident analysis and remediation system** built on a Go/Python split architecture. When an alert arrives, TARSy automatically selects the appropriate agent chain, executes multiple stages where specialized agents investigate using external tools (via MCP), and delivers comprehensive analysis and recommendations. For high-confidence findings, **action agents** can automatically execute remediation actions (e.g., shutting down a compromised workload) with built-in safety guardrails. For complex investigations, any agent with configured sub-agents automatically gains orchestration capabilities — dynamically dispatching sub-agents based on LLM reasoning, enabling adaptive multi-phase workflows. Chat agents can also become orchestrators through configuration.

The **Go Orchestrator** owns all orchestration logic: session management, chain execution, MCP tool execution, prompt building, conversation management, and real-time WebSocket streaming. The **Python LLM Service** is a stateless gRPC microservice that handles LLM provider interactions (Gemini, OpenAI, Anthropic, xAI, VertexAI), existing solely because LLM provider SDKs have best support in Python.

After an investigation completes, engineers can continue the conversation through **follow-up chat** - asking clarifying questions, requesting deeper analysis, or exploring different aspects of the incident. The chat agent maintains full access to the investigation context and tools, enabling continued exploration without restarting the analysis pipeline.

## Core Concept

```mermaid
graph LR
    A[Alert Arrives] --> B[Go Orchestrator]
    B --> C[Selects Agent Chain]
    C --> D["Stage 1: Data Collection"]
    D --> E["Stage 2: Analysis"]
    E --> F["Stage 3: Action (optional)"]
    F --> G["Engineers Review Results"]
```

## Architecture: Go/Python Split

```mermaid
graph TB
    subgraph goOrchestrator [Go Orchestrator]
        API["HTTP API (Echo v5)"]
        Queue[Worker Pool]
        Executor[Session Executor]
        AgentFW[Agent Framework]
        MCPClient["MCP Client (Go SDK)"]
        Events[Event System]
        WS[WebSocket Server]
    end

    subgraph pythonLLM [Python LLM Service]
        GRPC[gRPC Server]
        GoogleNative[GoogleNativeProvider]
        LangChain[LangChainProvider]
    end

    subgraph external [External Systems]
        DB[(PostgreSQL)]
        MCPServers["MCP Servers (kubectl, ArgoCD, etc.)"]
        LLMAPIs["LLM APIs (Gemini, OpenAI, Anthropic, xAI)"]
        Slack[Slack]
    end

    subgraph clients [Clients]
        Dashboard[React Dashboard]
        Monitoring[Monitoring Systems]
    end

    Dashboard --> API
    Dashboard --> WS
    Monitoring --> API

    API --> Queue
    Queue --> Executor
    Executor --> AgentFW
    AgentFW --> MCPClient
    AgentFW -->|gRPC| GRPC
    Events --> WS
    Executor --> Events

    MCPClient --> MCPServers
    GRPC --> GoogleNative
    GRPC --> LangChain
    GoogleNative --> LLMAPIs
    LangChain --> LLMAPIs

    Executor --> DB
    Events --> DB
    Executor --> Slack
```

## Key Components

### 1. Go Orchestrator

The Go backend is the brain of the system. It handles:

- **HTTP API** (Echo v5) for alert submission, session management, chat, and system health
- **Worker pool** with database-backed queue for session processing across multiple replicas
- **Chain execution** with sequential multi-stage workflows and parallel agent support
- **Agent framework** with pluggable iteration controllers
- **MCP client** (Go SDK v1.3.0) for executing external tools with stdio/HTTP/SSE transports
- **Event system** using PostgreSQL LISTEN/NOTIFY for cross-pod real-time streaming
- **WebSocket server** for dashboard live updates
- **Data masking** to prevent sensitive data from reaching LLM providers
- **Slack notifications** for session lifecycle events

### 2. Python LLM Service

A stateless gRPC microservice with a single RPC: `Generate(GenerateRequest) returns (stream GenerateResponse)`. It routes to two provider backends:

- **GoogleNativeProvider**: Gemini models via `google-genai` SDK with native thinking features, thought signatures for multi-turn reasoning, and native function calling
- **LangChainProvider**: Multi-provider support (OpenAI, Anthropic, xAI, Google, VertexAI) via LangChain ecosystem with structured tool calling

The Python service has zero orchestration state and zero MCP knowledge. It receives messages + config via gRPC, calls the LLM provider API, and streams response chunks back. The same Generate uses up to 3 total attempts when no chunks have been yielded yet — timeout, empty response, connection/protocol errors, HTTP 408, throttle 429, 404, and 5xx. Waits honor Retry-After / RetryInfo (capped at 60s) or full jitter; spend-cap 429s and hints above 60s fail fast as `provider_error`. Cache `400` uses a dedicated degrade path. Retry policy is hardcoded (no YAML). Exhausted retries surface to Go as `max_retries`. On eligible looping investigation-style calls it attaches Claude `cache_control` / GPT-5.6+ OpenAI implicit cache options when `GenerateRequest.prompt_cache` is set; all backends extract cache usage into `UsageInfo`. See [ADR-0026: Prompt Caching](adr/0026-prompt-caching.md), [ADR-0027: Transient LLM Outage Handling](adr/0027-llm-transient-outage.md), and [ADR-0028: LLM Retry Resilience](adr/0028-llm-retry-resilience.md).

### 3. Agent Chains & Orchestration

- **Multi-stage workflows** where specialized agents build upon each other's work
- Each chain consists of **sequential typed stages** (`investigation`, `synthesis`, `action`, `compose`, `chat`, `exec_summary`, `scoring`, `post_investigation`) with data accumulating between stages
- **Flexible chain definitions** via YAML configuration without code changes
- **Parallel execution support** where multiple agents investigate independently within a stage
- **Automatic synthesis** after parallel stages -- a SynthesisAgent unifies findings from multiple agents
- **Replica execution** for running the same agent multiple times with different providers for comparison
- **Dynamic orchestration** -- any agent with configured `sub_agents` automatically gains orchestration tools (`dispatch_agent`, `cancel_agent`, `list_agents`), dispatching sub-agents at runtime, reacting to partial results, and synthesizing findings adaptively

### 4. Specialized Agents & Controllers

Agents are specialized AI-powered components that analyze alerts using domain expertise and configurable iteration controllers. Agent behavior is governed by two orthogonal configuration axes:

- **`AgentType`** (`""` | `"synthesis"` | `"exec_summary"` | `"action"` | `"compose"` | `"scoring"` | `"post_investigation"`) — determines which controller runs the agent
- **`LLMBackend`** (`"google-native"` | `"langchain"`) — determines which Python SDK path handles LLM calls

**Three controller types** (text-based ReAct parsing was completely removed):

- **IteratingController**: Multi-turn tool-calling loop with tool definitions bound to the LLM (default, action and post-investigation agents). Works with any `LLMBackend` — `google-native` (Gemini native SDK) or `langchain` (multi-provider). Also handles implicit orchestration with push-based sub-agent result injection when the agent has a non-empty sub-agent catalog.
- **SingleShotController**: Tool-less single LLM call, parameterized via `SingleShotConfig`. Used for synthesis, executive summary, and compose (amended report after action). The exec-summary path also parses a last-line `LABELS:` trailer and persists canonical `session.labels`. See [ADR-0031: Session Labels](adr/0031-session-labels.md). With an active field set it then runs one field-extraction call and persists `session.fields`. See [Session Fields design](proposals/session-fields-design.md).
- **ScoringController**: 2-turn LLM conversation for session quality evaluation. Turn 1 produces an outcome-first score (0–100) with dimension-based analysis and failure tags; Turn 2 produces a tool improvement report (missing tools + existing tool improvements). Runs async after session completion via `ScoringExecutor`.

**Forced Conclusion**: When an iterating agent hits `max_iterations` or remaining parent time drops to the wrap-up reserve (`min(LLMCallTimeout, 3m)`), the system forces a conclusion -- one extra LLM call with the same tools bound and calling disabled, asking the agent to provide the best analysis with available data. Operator cancel stays fail-fast (no wrap-up). There is no pause/resume mechanism. See [ADR-0029: Sub-Agent Execution Limits](adr/0029-sub-agent-execution-limits.md).

**Provider Fallback**: All controller paths (iterating, forced conclusion, single-shot) support automatic fallback to alternative LLM providers when the primary fails. Fallback state is tracked per-execution; each new execution resets to the primary provider.

### 5. Implicit Orchestration

TARSy supports **dynamic, LLM-driven workflow orchestration** as an additive capability on any agent. When an agent resolves a non-empty sub-agent catalog at runtime, it automatically receives three orchestration tools and orchestrator prompt sections injected into its existing system prompt:

- **`dispatch_agent`** — fire-and-forget sub-agent dispatch, returns immediately
- **`cancel_agent`** — cancel a running sub-agent, with an optional short reason. The sub-agent stays `cancelled` (not failed) and records who stopped it. See [ADR-0032: Session Cancel Reason and Actor](adr/0032-session-cancel-reason.md)
- **`list_agents`** — check status of all dispatched sub-agents

Sub-agent results are **pushed automatically** into the orchestrator's conversation — no polling. The controller drains available results before each LLM call and waits when the LLM is idle but sub-agents are pending, enabling multi-phase investigation flows.

Orchestration is triggered by configuration, not agent type — any investigation agent or chat agent with `sub_agents` configured gains orchestration. Sub-agents are discovered via a `SubAgentRegistry` (agents with a `description` field). They run through the same execution path as any agent, creating real `AgentExecution` records linked to the parent via `parent_execution_id`. Built-in sub-agent-eligible agents include **WebResearcher** (google_search + url_context), **CodeExecutor** (code_execution), and **GeneralWorker** (pure reasoning).

Chat agents can also become orchestrators via `chat.sub_agents` (overrides chain-level) or by inheriting chain-level `sub_agents`.

**For detailed design**: See [ADR-0002: Orchestrator Agent](adr/0002-orchestrator-impl.md) (runtime mechanics), [ADR-0015: Implicit Orchestrator](adr/0015-implicit-orchestrator.md) (trigger and prompt model), [ADR-0029: Sub-Agent Execution Limits](adr/0029-sub-agent-execution-limits.md) (timeouts, wrap-up, `max_iterations` default), and [ADR-0032: Session Cancel Reason and Actor](adr/0032-session-cancel-reason.md) (`cancel_agent` reason)

### 6. Automated Actions

Action agents (`type: action`) enable automated remediation based on investigation findings. This is an ergonomic and safety layer on top of existing capabilities — not a new engine:

- **Auto-injected safety prompt** — the prompt builder injects a safety preamble requiring hard evidence before acting, preferring inaction over incorrect action, and explaining reasoning before executing tools. Domain-specific decision criteria (e.g., "shut down VMs only when classified MALICIOUS with HIGH confidence") stay in `custom_instructions`.
- **Controller:** Uses the same `IteratingController` as investigation agents — multi-turn tool calling with MCP tools.
- **Stage type derivation:** If all agents in a stage are `type: action`, the executor creates it as `stage_type: action`. This provides DB auditability (`WHERE stage_type = 'action'`), distinct dashboard rendering, and context flow to the exec summary.
- **Policy guardrails:** Two layers of control — `custom_instructions` describe decision criteria (when to act), `mcp_servers` configuration limits capability (what actions are possible).

The action stage typically runs after investigation/synthesis stages. It receives the upstream analysis via standard `BuildStageContext()`, evaluates findings, and executes justified actions via MCP tools. The action agent emits a **short memo** (decision, evidence, tools, outcome) — not a reprint of the investigation. After a successful action stage, the executor inserts an automatic **compose** sibling (`stage_type: compose`) only when an upstream investigation, synthesis, or prior compose report exists; it copy-edits that report with the action memo into the session report. Action-only chains skip compose. A later action stage may use the previous compose report as its upstream. Compose is fail-open: LLM failure marks the compose stage `failed` and falls back to mechanical concat; the session still completes.

**For detailed design**: See [ADR-0007: Automated Actions](adr/0007-automated-actions.md) and [ADR-0025: Action Report Compose Pass](adr/0025-action-report-compose.md)

### 7. MCP Integration & Tool Management

- **Go MCP SDK v1.3.0** for external tool integration (kubectl, ArgoCD, monitoring, etc.)
- **Three transport types**: stdio (command-line servers), HTTP (JSON-RPC endpoints), SSE (Server-Sent Events)
- **Per-agent-execution isolation** -- each agent execution gets its own MCP Client with independent sessions
- **Data masking** with hybrid approach: code-based structural maskers (K8s Secrets) + regex patterns
- **Tool result summarization** -- enabled by default for all MCP servers; large results (>5K tokens) are automatically summarized by an LLM call before being sent back to the investigating agent (can be disabled per-server). Operators can optionally set `defaults.summarization.llm_provider` and `defaults.summarization.llm_backend` to a cheaper named provider. A per-MCP-server overlay can set its own `llm_provider` and `llm_backend` for that server; unset keeps the investigating agent's model. On summarization LLM error, TARSy walks `defaults.summarization.fallback_list` when set, otherwise the calling agent's effective fallback list, locally (skipping names already attempted on that call, without switching the investigator or emitting `provider_fallback`) before MCP fail-open / `search_past_sessions` fail-closed. An empty fallback list keeps immediate fail-open / fail-closed. See [ADR-0030: Named Fallback Lists](adr/0030-named-fallback-lists.md).
- **Health monitoring** -- background service checks server health, attempts recovery, surfaces warnings

### 8. LLM Multi-Provider Support

Built-in support for multiple AI providers with zero-configuration defaults:

| Provider | Default Model | Context Window |
|----------|--------------|----------------|
| Google (default) | gemini-4-hydrogen | 1M tokens |
| OpenAI | gpt-6.1-sol | 1.05M tokens |
| Anthropic | claude-sonnet-5 | 1M tokens |
| xAI | grok-4.7 | 500K tokens |
| VertexAI | claude-sonnet-5 | 1M tokens |

**Per-chain/stage provider configuration**: Different stages can use different LLM providers for cost/performance optimization. Native thinking mode available for Gemini models with exposed internal reasoning. An optional `reasoning_effort` on the provider selects reasoning depth (`low`, `medium`, `high`, `xhigh`, `max`, or any other non-empty token). When the field is omitted, GPT 5.6+ (not IDs containing `-chat` or `-main`), Grok 4.6+, Gemini 3.8+ (not IDs containing `image`), and Claude 4.8+ are sent `high`; older models keep the previous payload. The effective effort is stored on each agent execution and each LLM interaction and shown next to the model in the dashboard.

**Automatic provider fallback**: When a primary provider fails (after Python-level retries are exhausted), the Go controller switches to the next provider whose name has not already been attempted this execution (the primary starts on that list — fallback does not walk back). Which list an execution walks is resolved from a named catalog (`fallback_lists` + `fallback_list`); deprecated inline `fallback_providers` still loads. Triggers are error-code-aware: immediate for `max_retries` or missing credentials; after two consecutive failures for other transient errors (including spend-cap 429s that Python did not retry), with consecutive counters reset after a successful iterating LLM call. No-partial provider errors are recorded as timeline `error` events and are not appended to the model conversation. Adaptive streaming timeouts (initial response, stall detection, max call) reduce time wasted on unresponsive providers. Fallback events are recorded in the timeline and surfaced in the dashboard. See [ADR-0003: LLM Provider Fallback](adr/0003-llm-provider-fallback.md), [ADR-0030: Named Fallback Lists](adr/0030-named-fallback-lists.md), [ADR-0027: Transient LLM Outage Handling](adr/0027-llm-transient-outage.md), and [ADR-0028: LLM Retry Resilience](adr/0028-llm-retry-resilience.md).

### 9. Real-time Dashboard

- **React 19 + TypeScript + Vite 7 + MUI 7** single-page application
- **Session list** with filtering by status, alert type, chain, date range, session labels (`label=` JSON contains; `label_scope=any|none|names_or_none` for any non-empty labels, unlabeled sessions, or names OR unlabeled), post-investigation outcome (`post_investigation=acted|ran|none`), and full-text search (searches session fields + timeline event content via PostgreSQL FTS with GIN index). Historical list and triage show stored `labels` in a Labels column (chips); session detail shows them next to the alert type. See [ADR-0031: Session Labels](adr/0031-session-labels.md) and [ADR-0034: Browser Notifications](adr/0034-browser-notifications.md). Cancelled sessions show who cancelled and an optional reason on the status tooltip (list, triage, session header); cancelled work is not rendered as a failure. See [ADR-0032: Session Cancel Reason and Actor](adr/0032-session-cancel-reason.md).
- **In-session search** for terminated sessions — client-side substring matching with highlight, auto-expand of collapsed stages, and match navigation
- **Session deep links** — shareable `/sessions/:id?stage=…[&event=…]` URLs that expand the target stage/event and scroll to it (copy-link affordances on the timeline; no backend API changes). See [ADR-0021: Session Deep Links](adr/0021-session-deep-links.md)
- **Conversation timeline** with real-time LLM streaming (thinking, tool calls, final answers)
- **Parallel execution tabs** for viewing multiple agent results side by side
- **Orchestrator sub-agent cards** inline in the conversation timeline, with collapsible sub-agent detail and real-time streaming
- **Trace view** with hierarchical LLM/MCP interaction details for debugging, including nested sub-agent traces. Session stages, executions, and trace interactions show a stored reasoning effort next to the model
- **Session scoring** with color-coded score badges, dedicated scoring page with full reports (score analysis, failure tags, tool improvement report), and real-time scoring status updates
- **Alert submission interface** with MCP tool override selection
- **Usage page** (`/usage`) for date-window fleet token and estimated-cost dig-in; soft Est. $ next to tokens on list/detail/execution surfaces when cost estimation is enabled. Model labels include a stored reasoning effort (`model (effort)`), and the by-model table and cost chart split on that label
- **System status page** with MCP server health and a read-only Config Viewer tab (includes the `fallback_lists` catalog and raw `fallback_list` selectors, the `label_maps` catalog and raw `label_map` selectors, and each chain's `post_investigation` entries). See [ADR-0019](adr/0019-config-viewer.md), [ADR-0030](adr/0030-named-fallback-lists.md), [ADR-0031](adr/0031-session-labels.md), and [ADR-0035: Post-Investigation Agents](adr/0035-post-investigation-agents.md).
- **Triage view** with review workflow for post-investigation human triage — sessions grouped by review status (`needs_review`, `in_progress`, `reviewed`), self-claim assignment, complete with `quality_rating` and `action_taken`, and real-time updates via `review.status` WebSocket events
- **Review notifications** — while a dashboard tab is open, the tab icon, title, and header switch show how many completed sessions still need review, and a background tab raises one desktop toast per newly matching session. Both signals share a browser-local label selection (default `ban` and `action`). Opening the dashboard asks for notification permission while desktop notifications are on and the browser has not been asked. Left nav → **Settings** (`/settings`) holds the two signal switches, the label field, notification permission, and a reset to those defaults. Slack is unchanged. See [ADR-0034: Browser Notifications](adr/0034-browser-notifications.md).
- **WebSocket-driven updates** with automatic reconnection and event catchup

### 10. Follow-up Chat

- **Interactive investigation continuation** after sessions reach terminal state (completed, failed, timed out)
- **Context preservation** -- chat agent receives the full investigation timeline as context, plus the posted executive-summary footer (not session `labels`). See [ADR-0031: Session Labels](adr/0031-session-labels.md).
- **Same tool access** -- uses the original investigation's MCP server configuration
- **Unified timeline** -- chat messages appear inline with investigation stages
- **Real-time streaming** -- follow-up responses stream through the same WebSocket infrastructure

### 11. Slack Notifications

TARSy can automatically send Slack notifications when alert processing starts (for Slack-originated alerts) and reaches a terminal status (completed, failed, timed out, cancelled). Cancelled notifications attribute the actor and optional reason; they are not an error body. The system supports both standard channel notifications and threaded replies to alert messages via fingerprint correlation. See [ADR-0032: Session Cancel Reason and Actor](adr/0032-session-cancel-reason.md).

**For complete Slack setup guide**: See [Slack Integration Documentation](slack-integration.md)

### 12. Session Usage Cost

TARSy estimates USD cost for LLM interactions at write time (list prices from a LiteLLM catalog + YAML overrides + time-bounded promotions + bundled snapshot). Soft **Est. $** appears next to tokens on Alert History, session detail, and parallel/sub-agent surfaces when cost estimation is enabled (default on). A dedicated **Usage** page (`/usage`) provides date-window fleet dig-in (tokens and estimated cost) via `GET /api/v1/usage/summary`, and estimated-cost charts via `GET /api/v1/usage/series`. Estimates are not invoice truth.

Provider prompt caching (Claude `cache_control`, GPT-5.6+ OpenAI implicit looping cache, Gemini implicit) is measured and priced: `input_tokens` is uncached input; cache read/create are stored and billed separately. Trace LLM list/detail show per-call cache counts; Usage totals and by-model SUMs them. The session header shows session-level cache read, cache create, and thinking when those sums are non-zero. The session list returns the same sums in the token aggregate it already runs per row and shows them in a tooltip. `ExecutionOverview` does not. Cluster kill switch: `system.prompt_caching.enabled` (default on; does not disable Gemini implicit caching).

**For operator guide and design:** See [Session Usage Cost Estimation](session-usage-cost.md), [ADR-0020: Session Usage Cost](adr/0020-session-usage-cost.md), [ADR-0023: Cost Promotions](adr/0023-cost-promotions.md), [ADR-0026: Prompt Caching](adr/0026-prompt-caching.md), and [ADR-0033: Usage Charts](adr/0033-usage-charts.md).

### 13. Prometheus Metrics

TARSy exports Prometheus metrics via a `/metrics` endpoint on the existing HTTP server (port 8080, unauthenticated). Metrics cover session lifecycle, worker pool health, LLM call performance, MCP tool reliability, HTTP request patterns, and WebSocket connections.

- **Session metrics**: submission counts, terminal state counts, processing duration, queue wait time, active/queued gauges (DB-polled); session-label parse failures after reminder (`tarsy_session_labels_parse_failures_total`)
- **Worker metrics**: configured workers, active workers (event-driven), orphan recovery count
- **LLM metrics**: call counts, errors, duration histograms, token usage (`direction` includes `input` / `output` / `thinking` / `cache_read` / `cache_creation`), provider fallback events — labeled by `provider`+`model`
- **MCP metrics**: call counts, errors, duration histograms, health status — labeled by `server`+`tool`
- **HTTP metrics**: request counts and duration via Echo middleware — labeled by `method`+`path`+`status_code`
- **WebSocket metrics**: active connection gauge

Custom histogram buckets are tuned per metric type (LLM 1–180s, MCP 0.1–60s, sessions 30s–40min). Standard Go runtime/process metrics are included via the default registry.

**For detailed design**: See [ADR-0010: Prometheus Metrics](adr/0010-prometheus-metrics.md)

### 14. Session Scoring & Evaluation

After an investigation completes, TARSy can automatically evaluate the quality of the investigation through session scoring. The scoring uses an outcome-first evaluation framework: conclusion quality determines the score range (60-100 correct / 35-59 partial / 0-34 wrong), then process quality (evidence gathering, tool utilization, analytical reasoning, investigation completeness) places the score within that range. The judge produces a detailed score analysis with failure tags for aggregation, and a tool improvement report identifying both missing MCP tools and improvements to existing tools.

- **Outcome-first evaluation** — the most important question is whether the investigation reached the right conclusion. A wrong conclusion can never produce a high score, regardless of process quality.
- **Failure vocabulary** — a set of failure pattern terms (e.g., `premature_conclusion`, `missed_available_tool`) is injected into the prompt as non-constraining guidance. Server-side `strings.Contains` scanning extracts matched tags into a `failure_tags` JSON column for aggregation queries.
- **Async, fail-open** — scoring fires in a background goroutine after session completion and never delays results. Scoring failures don't affect session status.
- **ScoringExecutor** (`pkg/queue/scoring_executor.go`) — orchestrates the full scoring workflow: context gathering, stage/execution creation, controller invocation, result persistence, event publishing.
- **ScoringController** — 2-turn LLM conversation: Turn 1 evaluates the investigation (5 dimensions → holistic score + failure tags); Turn 2 produces a tool improvement report (missing tools + existing tool improvements).
- **Re-scoring** — `POST /api/v1/sessions/:id/score` triggers on-demand re-scoring. Old scores are preserved as history; the dashboard shows the latest completed score.
- **Dashboard integration** — color-coded score badges on session list, score indicator on session detail, and a dedicated scoring page with full reports.
- **Configurable per chain** — scoring can be enabled/disabled and configured with different LLM providers per chain.
- **Session labels** — the judge sees stored `labels` (including `[]` / null) under the executive-summary footer, without the label-map catalog. See [ADR-0031: Session Labels](adr/0031-session-labels.md).

**For detailed design**: See [ADR-0008: Session Scoring](adr/0008-session-scoring.md) and [ADR-0011: Scoring Framework Redesign](adr/0011-scoring-framework-redesign.md)

#### Post-Investigation Agents

Chains can declare `post_investigation:` entries: agents (`type: post_investigation`) that run after **automatic** scoring completes and act outside the investigation through their own MCP servers — for example opening an issue or a ticket. TARSy ships only the mechanism; what an agent does is configuration.

- **Trigger** — `ScoringExecutor` calls `PostInvestigationExecutor.RunAsync` (`pkg/queue/post_investigation_executor.go`) after an auto-triggered score completes. API re-scores never trigger it, so each session runs its entries at most once.
- **Gate** — optional `min_score`, `labels_any`, `labels_none` (AND; label names match case-insensitively). An unset field is no condition. A miss creates no stage. The session stores the entry name and reason (`post_investigation_skips`), and session detail shows a Skipped row. The list indicator stays off.
- **Execution** — one `post_investigation` stage + agent execution per passing entry (created sequentially, then run concurrently with a per-entry `timeout`, default 10m). Context: session metadata and dashboard link, final report, executive summary, labels and the scoring verdict; `include_investigation: true` adds the full timeline. Entry-level `sub_agents` and memory tools (no briefing) are supported; the session's per-alert MCP override is not applied.
- **Outcome** — the agent's memo is the stage's final analysis; its YES/NO marker is stored in the stage's `actions_executed`. Session-level `actions_executed` keeps counting action stages only.
- **Fail-open** — failures mark only that entry's stage failed; session status, score and final analysis are never changed.
- **Shutdown and recovery** — `queue.post_investigation_shutdown_timeout` (default 3m) drains in-flight runs after scoring's drain (so scoring that completes during it still starts its agents); startup and periodic stale recovery fail abandoned stages.
- **Metric** — `tarsy_post_investigation_runs_total{chain, name, outcome}`.
- **Dashboard and API** — session detail shows a Post-investigation card (ran entries: status, Acted / No action, memo with links; gate misses: Skipped and the reason) that updates live; the session list and triage show an indicator when post-investigation ran (green when it acted), and the list filters on `post_investigation=acted|ran|none`. The list and triage tooltips open those artifact URLs as links. API fields: `stages[].actions_executed` and `post_investigation_skips` on session detail, `has_post_investigation` / `post_investigation_acted` / `post_investigation_links` on list rows.

**For detailed design**: See [ADR-0035: Post-Investigation Agents](adr/0035-post-investigation-agents.md)

### 15. Investigation Memory

TARSy learns from past investigations through a memory system that extracts, stores, and retrieves discrete learnings across sessions. After each scored investigation, a **Reflector** (separate LLM call within the scoring stage) analyzes the investigation and its quality evaluation to extract reusable learnings — facts about infrastructure, successful investigation strategies, and anti-patterns to avoid.

- **Three memory categories** — `semantic` (infrastructure facts), `episodic` (specific investigation experiences), `procedural` (investigation strategies and anti-patterns)
- **Hybrid retrieval** — vector similarity (pgvector HNSW) + keyword boosting (tsvector/GIN) fused via Reciprocal Rank Fusion (RRF). Every result must pass the vector similarity threshold (0.7) — keywords only re-rank, never create standalone matches (precision over recall). Confidence weighting promotes human-reviewed memories, and temporal decay (90-day half-life) fades unreinforced ones. Project is the hard security filter
- **Hybrid injection** — top N memories (default: 5) auto-injected into the system prompt as Tier 4 ("Lessons from Past Investigations"). A `recall_past_investigations` tool enables deeper memory search; a `search_past_sessions` tool provides entity-level recall from raw investigation history via full-text search with LLM summarization
- **In-prompt deduplication** — the Reflector sees existing memories and decides what to create, reinforce, or deprecate in one pass, avoiding separate dedup logic
- **Human review refinement** — `quality_rating` from review adjusts memory confidence (multiplicative). `investigation_feedback` text triggers a background Reflector variant that creates corrective memories at high confidence (0.9)
- **Embedded extraction** — runs as a separate LLM call within the scoring stage, reusing the investigation context already built for scoring. No new infrastructure needed
- **Embedding** — configurable via `defaults.memory.embedding`. Built-in default: Google `gemini-embedding-2-preview` at 768 dimensions using the existing `GOOGLE_API_KEY`
- **Dashboard integration** — "Injected Memories" and "Extracted Learnings" cards on the session detail page. Memory CRUD via REST API

**For detailed design**: See [ADR-0014: Investigation Memory](adr/0014-investigation-memory.md)

## How It Works

### Alert Processing Flow

```mermaid
sequenceDiagram
    participant M as Monitoring System
    participant API as Go API Server
    participant DB as PostgreSQL
    participant W as Worker Pool
    participant E as Session Executor
    participant A as Agent + Controller
    participant MCP as MCP Servers
    participant LLM as Python LLM Service
    participant WS as WebSocket
    participant D as Dashboard

    M->>API: POST /api/v1/alerts
    API->>DB: Create session (PENDING)
    API-->>M: 200 OK (session_id)

    Note over W: Background worker checks capacity
    W->>DB: Claim next session (FOR UPDATE SKIP LOCKED)
    W->>E: Execute session
    E->>E: Resolve chain config
    E->>E: Download runbook (if configured)

    loop For each stage in chain
        E->>A: Execute agent(s) for stage
        A->>MCP: List available tools
        MCP-->>A: Tool definitions

        loop IteratingController iterations
            A->>LLM: Generate (messages + tools) via gRPC
            LLM-->>A: Stream response chunks
            A-->>WS: Stream thinking + response to dashboard

            alt Tool calls in response
                A->>MCP: Execute tool calls
                MCP-->>A: Tool results (masked + summarized)
                A->>A: Append tool results, continue loop
            else No tool calls (final answer)
                A->>A: Extract final analysis
            end
        end

        E->>DB: Store stage results
        E-->>WS: Publish stage status
    end

    Note over E: After a successful action stage, insert compose sibling<br/>only if investigation/synthesis/prior-compose report exists (fail-open;<br/>skip action-only chains)
    E->>E: Execute exec_summary stage (SingleShotController; parse LABELS trailer)
    E->>DB: Update session (completed; executive_summary + labels)
    E-->>WS: Publish session status
    D->>D: Engineers review analysis
```

### IteratingController Iteration Detail

For agents using the IteratingController, the investigation follows a structured function calling pattern:

```mermaid
sequenceDiagram
    participant C as Controller
    participant LLM as Python LLM Service
    participant MCP as MCP Servers

    C->>LLM: Messages + tool definitions (gRPC stream)

    loop Investigation iterations (up to max_iterations)
        LLM-->>C: Streaming response (thinking + text + tool calls)
        Note over LLM,C: Thinking: internal reasoning (Gemini native)<br/>Tool calls: structured function declarations

        alt Tool calls in response
            C->>C: Store assistant message with tool calls
            loop For each tool call
                C->>MCP: Execute tool (via ToolExecutor)
                MCP-->>C: Tool result (masked, optionally summarized)
                C->>C: Append tool result message (role=tool)
            end
            C->>LLM: Continue with updated conversation
        else No tool calls
            C->>C: This IS the final answer
            Note over C: Create final_analysis timeline event
        end
    end

    alt Max iterations reached or remaining time at wrap-up reserve
        C->>LLM: Force conclusion (tools bound, calling disabled)
        Note over C,LLM: "Provide your best analysis<br/>with the data collected so far"
        LLM-->>C: Forced final answer
    end
```

### Forced Conclusion

When an iterating agent reaches its configured `max_iterations` limit, or remaining parent time drops to the wrap-up reserve (`min(LLMCallTimeout, 3m)`), the system forces a conclusion rather than leaving the investigation incomplete. The controller makes one extra LLM call with the **same tool list bound** and calling disabled, asking the agent to synthesize everything it has learned into a final analysis. This keeps the looping prompt-cache prefix stable and ensures every investigation produces actionable output. Timeline metadata records `reason: max_iterations` or `reason: time_budget`. Operator cancel stays fail-fast.

**Hierarchical iteration configuration** allows fine-grained control:
- **System defaults** (built-in `max_iterations: 40`)
- **Agent-level** override
- **Chain-level** override
- **Stage-level** override
- **Parallel agent-level** override (highest precedence)

See [ADR-0029: Sub-Agent Execution Limits](adr/0029-sub-agent-execution-limits.md).

### Follow-up Chat

After a session reaches a terminal state (completed, failed, or timed out), engineers can start a chat conversation to ask follow-up questions. The chat agent receives the full investigation timeline as context and has access to the same MCP tools. Responses stream in real-time and appear inline in the conversation timeline.

Chat is on by default: omit the `chat:` block, or omit `enabled` / `agent` on it, to use built-in `ChatAgent`. Set `chat.enabled: false` to disable follow-up chat for that chain.

Chat is a **prompt concern, not a controller concern** -- the same IteratingController and SingleShotController handle both investigation and chat. The `ChatContext` on the execution context triggers chat-specific prompting.

## Authentication & Access Control

TARSy supports two authentication paths for different client types:

### Browser Access (OAuth2-Proxy)

OAuth2-proxy handles GitHub OAuth authentication for browser-based access. The dashboard and API are protected behind cookie-based sessions.

### API Client Access (kube-rbac-proxy)

For programmatic API access in Kubernetes/OpenShift environments, kube-rbac-proxy validates ServiceAccount tokens via the Kubernetes TokenReview API and checks authorization via SubjectAccessReview.

```mermaid
graph LR
    Browser -->|GitHub OAuth| OAuth2Proxy["oauth2-proxy (:4180)"]
    APIClient -->|SA Token| KubeRBAC["kube-rbac-proxy (:8443)"]
    OAuth2Proxy --> TARSy["TARSy API (:8080)"]
    KubeRBAC --> TARSy
    Health[Health Probes] --> TARSy
```

### Development Modes

- **Host dev** (`make dev`): Direct access to TARSy API without authentication
- **Container dev** (`make containers-deploy`): Full stack with OAuth2-proxy for real auth testing
- **OpenShift**: Production deployment with both auth paths active

## Agent Intelligence Model

Each agent operates with a tiered knowledge system composed into its system prompt:

0. **Dynamic context** (Tier 0): Wall-clock UTC time plus `WEEKEND` / `GLOBAL_HOLIDAY` / `WEEKDAY` classification and a staffing hint (`system.holidays` in `tarsy.yaml`; defaults to New Year's Day and Christmas when unset). Agents read this block rather than deriving dates from alert timestamps — typically as a soft signal when humans are less likely to review promptly. See [ADR-0022: Tier 0 Calendar and Staffing Context](adr/0022-tier0-calendar-staffing.md).
1. **General SRE Instructions**: Universal best practices for incident response
2. **MCP Server Instructions**: Tool-specific guidance from each configured MCP server
3. **Required Skills** (Tier 2.5): Domain knowledge injected directly from `required_skills` — always present in the prompt
4. **On-Demand Skill Catalog** (Tier 2.6): Available skills listed by name and description, loadable at runtime via the `load_skill` tool
5. **Agent Custom Instructions**: Domain expertise specific to the agent's specialty area
6. **Lessons from Past Investigations** (Tier 4): Auto-injected memories from past investigations, retrieved by semantic similarity (investigation sessions only, when memory is enabled). See [ADR-0014: Investigation Memory](adr/0014-investigation-memory.md)

**Agent Skills** provide modular, reusable knowledge blocks (environment context, classification criteria, report formats) that replace duplicated `custom_instructions` content. Skills follow the industry-standard `SKILL.md` format and are discovered from `<configDir>/skills/` at startup. The `skills` field controls the on-demand catalog (nil = all, `[]` = none), while `required_skills` controls prompt injection — both fields are independent and validated against the registry separately. On-demand skills are loaded via the `load_skill` tool when the LLM determines they're relevant. See [ADR-0012: Agent Skills](adr/0012-agent-skills.md).

When an agent has a non-empty **sub-agent catalog** (resolved from `sub_agents` configuration), an additional behavioral layer is auto-injected after the tiers — orchestration strategy, sub-agent catalog, and result delivery mechanics. For **action agents** (`type: action`), a safety-focused behavioral layer is auto-injected — requiring hard evidence before acting, preferring inaction over incorrect action, explaining reasoning before tools, and emitting a short action memo rather than reprinting the investigation. The investigation-first session report is produced by the compose stage ([ADR-0025](adr/0025-action-report-compose.md)). These layers are injected automatically by the prompt builder so that custom agents receive their respective behavioral guidance without duplicating it in custom instructions.

Additionally, **runbook content** (fetched from GitHub or using a configured default) is injected into the user prompt for alert-specific investigation procedures.

## Deployment Architecture

TARSy uses a single-pod multi-container architecture:

```mermaid
graph TB
    subgraph pod [TARSy Pod]
        OAuth2["oauth2-proxy (:4180)<br/>Browser auth"]
        KRBAC["kube-rbac-proxy (:8443)<br/>API client auth"]
        Tarsy["TARSy Go (:8080)<br/>Backend + Dashboard"]
        LLMSvc["LLM Service (:50051)<br/>Python gRPC"]
    end

    subgraph dbPod [Database Pod]
        PG["PostgreSQL (:5432)"]
        PVC[Persistent Volume]
    end

    Route[OpenShift Route] --> OAuth2
    OAuth2 --> Tarsy
    KRBAC --> Tarsy
    Tarsy -->|gRPC| LLMSvc
    Tarsy --> PG
    PG --> PVC
```

All 4 containers share localhost network within the pod. The same container images work for both podman-compose (development) and OpenShift (production).

## Extensibility

- **New Agent Types**: Add custom agents via `agents` section in `tarsy.yaml` with MCP servers, instructions, LLM backend, and iteration configuration
- **Agent Skills**: Add reusable domain knowledge as `SKILL.md` files in `<configDir>/skills/`. `skills` controls on-demand catalog (nil = all, `[]` = none), `required_skills` injects into prompt — both independent. See [ADR-0012](adr/0012-agent-skills.md)
- **New MCP Servers**: Integrate additional diagnostic tools via `mcp_servers` section (stdio, HTTP, or SSE transports)
- **New Agent Chains**: Deploy multi-stage workflows via `agent_chains` section with alert type mappings, parallel execution, and synthesis
- **Dynamic Orchestration**: Any agent with configured `sub_agents` automatically gains orchestration tools for LLM-driven sub-agent dispatch. Configure guardrails via `orchestrator:` block on any agent (`max_concurrent_agents`; optional `agent_timeout` clamped to remaining parent — omit to use session/chat time). `sub_agents` can be set at chain/stage/agent level. Chat agents can also become orchestrators via `chat.sub_agents`. See [ADR-0015](adr/0015-implicit-orchestrator.md) and [ADR-0029](adr/0029-sub-agent-execution-limits.md)
- **Automated Actions**: Use `type: action` agents to enable remediation based on investigation findings. Safety prompt auto-injected, stage type derived for DB auditability and dashboard rendering. Configure which MCP tools (actions) are available and what decision criteria to apply via `custom_instructions`. After a successful action stage, an automatic compose pass copy-edits the upstream investigation, synthesis, or prior compose report with the action memo into session `final_analysis` (skipped on action-only chains; a later action may use the previous compose report; fail-open). See [ADR-0007](adr/0007-automated-actions.md) and [ADR-0025](adr/0025-action-report-compose.md)
- **Post-Investigation Agents**: Use `type: post_investigation` agents in a chain's `post_investigation:` block to act on finished, scored investigations outside TARSy (issues, tickets, notifications), gated by score and labels. See [Post-Investigation Agents](#post-investigation-agents) and [ADR-0035](adr/0035-post-investigation-agents.md)
- **Session label maps**: Optional `label_maps` catalog plus last-non-empty `defaults.label_map` / `chain.label_map` (empty inherits; all empty → injected `builtin` watch/action/noise). See [ADR-0031](adr/0031-session-labels.md)
- **LLM Provider Configuration**: Override built-in providers or add custom proxy configurations via `llm-providers.yaml`
- **Per-Alert MCP Override**: Fine-grained tool control per alert request via the `mcp_selection` API field
- **Integration Points**: Connect with monitoring systems (AlertManager, PagerDuty) and notification systems (Slack)

**Example chain configuration** (`deploy/config/tarsy.yaml`):
```yaml
agent_chains:
  parallel-investigation:
    alert_types: ["CriticalIncident"]
    llm_provider: "google-default"
    stages:
      - name: "parallel-analysis"
        agents:
          - name: "KubernetesAgent"
            llm_backend: "google-native"
            llm_provider: "gemini-3.1-pro"
            custom_instructions: "Focus on pod health, resource limits, and recent restarts"
          - name: "KubernetesAgent"
            llm_backend: "langchain"
            llm_provider: "anthropic-default"
            custom_instructions: "Focus on networking, service endpoints, and ingress"
        max_iterations: 15
        synthesis_llm_provider: "openai-default"
    chat:
      # enabled/agent optional (defaults: on, ChatAgent)
      llm_provider: "google-default"
```

## Next Steps

For detailed technical implementation, file paths, interfaces, data models, and deployment information, see the comprehensive [Functional Areas Design Document](functional-areas-design.md).
