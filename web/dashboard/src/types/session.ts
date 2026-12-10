/**
 * Session-related types derived from Go models (pkg/models/session.go).
 */

/** Cost completeness for session / execution aggregates. */
export type CostCompleteness = 'complete' | 'partial' | 'none';

/** Single session in the dashboard list with pre-computed stats. */
export interface DashboardSessionItem {
  id: string;
  alert_type: string | null;
  chain_id: string;
  status: string;
  author: string | null;
  created_at: string;
  started_at: string | null;
  completed_at: string | null;
  duration_ms: number | null;
  error_message: string | null;
  cancelled_by?: string | null;
  cancel_reason?: string | null;
  executive_summary: string | null;
  labels: string[] | null;
  llm_interaction_count: number;
  mcp_interaction_count: number;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  thinking_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  estimated_cost_usd?: number | null;
  cost_completeness?: CostCompleteness;
  total_stages: number;
  completed_stages: number;
  has_parallel_stages: boolean;
  has_sub_agents: boolean;
  has_action_stages: boolean;
  actions_executed: boolean | null;
  has_post_investigation: boolean;
  post_investigation_acted: boolean;
  /** True while a post-investigation stage is pending or active. */
  post_investigation_in_progress?: boolean;
  /** http(s) URLs from post-investigation memos. Absent when there are none. */
  post_investigation_links?: string[];
  chat_message_count: number;
  provider_fallback_count: number;
  current_stage_index: number | null;
  current_stage_id: string | null;
  matched_in_content: boolean;
  latest_score?: number | null;
  scoring_status?: string | null;
  review_status?: string | null;
  assignee?: string | null;
  quality_rating?: string | null;
  action_taken?: string | null;
  investigation_feedback?: string | null;
  feedback_edited?: boolean;
  feedback_edited_by?: string | null;
  feedback_edited_at?: string | null;
}

/** Active (in-progress / cancelling) session. */
export interface ActiveSessionItem {
  id: string;
  alert_type: string | null;
  chain_id: string;
  status: string;
  author: string | null;
  created_at: string;
  started_at: string | null;
  current_stage_index: number | null;
  current_stage_id: string | null;
}

/** Pending session waiting for a worker. */
export interface QueuedSessionItem {
  id: string;
  alert_type: string | null;
  chain_id: string;
  status: string;
  author: string | null;
  created_at: string;
  queue_position: number;
}

/** Enriched session detail response. */
export interface SessionDetailResponse {
  // Core fields
  id: string;
  alert_data: string;
  alert_type: string | null;
  status: string;
  chain_id: string;
  author: string | null;
  error_message: string | null;
  cancelled_by?: string | null;
  cancel_reason?: string | null;
  final_analysis: string | null;
  executive_summary: string | null;
  executive_summary_error: string | null;
  labels: string[] | null;
  /** Session fields: null (none / failed / running), {} (no values), or name → values. */
  fields: Record<string, string[]> | null;
  runbook_url: string | null;
  slack_message_fingerprint?: string | null;
  mcp_selection?: Record<string, unknown>;

  // Timestamps
  created_at: string;
  started_at: string | null;
  completed_at: string | null;

  // Computed fields
  duration_ms: number | null;
  chat_enabled: boolean;
  chat_id: string | null;
  chat_message_count: number;
  total_stages: number;
  completed_stages: number;
  failed_stages: number;
  has_parallel_stages: boolean;
  has_action_stages: boolean;
  actions_executed: boolean | null;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  thinking_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  cost_estimation_enabled?: boolean;
  estimated_cost_usd?: number | null;
  cost_completeness?: CostCompleteness;
  unpriced_interaction_count?: number;
  llm_interaction_count: number;
  mcp_interaction_count: number;
  current_stage_index: number | null;
  current_stage_id: string | null;

  // Scoring fields
  latest_score?: number | null;
  scoring_status?: string | null;
  score_id?: string | null;

  // Configured post-investigation entries that did not run. Absent when every
  // configured entry ran, or the chain has none.
  post_investigation_skips?: PostInvestigationSkip[] | null;

  // Review fields
  review_status?: string | null;
  assignee?: string | null;
  quality_rating?: string | null;
  action_taken?: string | null;
  investigation_feedback?: string | null;
  feedback_edited?: boolean;
  feedback_edited_by?: string | null;
  feedback_edited_at?: string | null;

  // Stage list
  stages: StageOverview[];
}

/** Why one configured post-investigation entry did not run. */
export interface PostInvestigationSkip {
  name: string;
  detail: string;
}

/** Session status poll response (GET /api/v1/sessions/:id/status). */
export interface SessionStatusResponse {
  id: string;
  status: string;
  final_analysis: string | null;
  executive_summary: string | null;
  error_message: string | null;
  cancelled_by?: string | null;
  cancel_reason?: string | null;
  labels: string[] | null;
  /** Session fields: null (none / failed / running), {} (no values), or name → values. */
  fields: Record<string, string[]> | null;
  review_status?: string | null;
  assignee?: string | null;
  quality_rating?: string | null;
  action_taken?: string | null;
  investigation_feedback?: string | null;
}

/** Summary of a stage within the session detail. */
export interface StageOverview {
  id: string;
  stage_name: string;
  stage_index: number;
  stage_type: string;
  status: string;
  parallel_type: string | null;
  expected_agent_count: number;
  referenced_stage_id?: string;
  started_at: string | null;
  completed_at: string | null;
  /** Set for action and post_investigation stages once the YES/NO marker is parsed. */
  actions_executed?: boolean | null;
  executions?: ExecutionOverview[];
}

/** Summary of an agent execution within a stage. */
export interface ExecutionOverview {
  execution_id: string;
  agent_name: string;
  agent_index: number;
  status: string;
  llm_backend: string;
  llm_provider: string | null;
  model_name?: string | null;
  reasoning_effort?: string | null;
  started_at: string | null;
  completed_at: string | null;
  duration_ms: number | null;
  error_message: string | null;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  estimated_cost_usd?: number | null;
  cost_completeness?: CostCompleteness;
  unpriced_interaction_count?: number;
  parent_execution_id?: string | null;
  task?: string | null;
  original_llm_provider?: string | null;
  original_llm_backend?: string | null;
  original_model_name?: string | null;
  original_reasoning_effort?: string | null;
  fallback_reason?: string | null;
  fallback_error_code?: string | null;
  fallback_attempt?: number | null;
  sub_agents?: ExecutionOverview[];
}

/** Session summary response. */
export interface SessionSummaryResponse {
  session_id: string;
  total_interactions: number;
  llm_interactions: number;
  mcp_interactions: number;
  input_tokens: number;
  output_tokens: number;
  total_tokens: number;
  cost_estimation_enabled?: boolean;
  estimated_cost_usd?: number | null;
  cost_completeness?: CostCompleteness;
  unpriced_interaction_count?: number;
  total_duration_ms: number | null;
  chain_statistics: ChainStatistics;
  total_score?: number | null;
  scoring_status?: string | null;
}

/** Stage counts for session summary. */
export interface ChainStatistics {
  total_stages: number;
  completed_stages: number;
  failed_stages: number;
  current_stage_index: number | null;
}

/** Active sessions response. */
export interface ActiveSessionsResponse {
  active: ActiveSessionItem[];
  queued: QueuedSessionItem[];
}

/** Investigation memory item from the memory API. */
export interface MemoryItem {
  id: string;
  project: string;
  content: string;
  category: 'semantic' | 'episodic' | 'procedural';
  valence: 'positive' | 'negative' | 'neutral';
  confidence: number;
  seen_count: number;
  source_session_id: string;
  alert_type: string | null;
  chain_id: string | null;
  deprecated: boolean;
  created_at: string;
  updated_at: string;
  last_seen_at: string;
}

/** Timeline event from GET /sessions/:id/timeline. */
export interface TimelineEvent {
  id: string;
  session_id: string;
  stage_id: string | null;
  execution_id: string | null;
  parent_execution_id?: string | null;
  sequence_number: number;
  event_type: string;
  status: string;
  content: string;
  metadata: Record<string, unknown> | null;
  created_at: string;
  updated_at: string;
}
