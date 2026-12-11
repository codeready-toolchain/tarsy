import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import SessionHeader from '../../components/session/SessionHeader';
import { cancelSession } from '../../services/api';
import { SESSION_STATUS, MAX_CANCEL_REASON_LENGTH } from '../../constants/sessionStatus';
import type { SessionDetailResponse } from '../../types/session';

vi.mock('../../config/env.ts', () => ({
  config: { isDevelopment: false, isProduction: true },
  DASHBOARD_VERSION: 'test',
  urls: {
    api: { base: '', health: '/health' },
    websocket: { base: 'ws://localhost:8080', path: '/api/v1/ws' },
    oauth: { signIn: '/oauth2/sign_in', signOut: '/oauth2/sign_out', userInfo: '/oauth2/userinfo' },
  },
}));

vi.mock('../../services/api.ts', () => ({
  cancelSession: vi.fn(),
  triggerScoring: vi.fn(),
  handleAPIError: vi.fn((error: unknown) => String(error)),
}));

const mockCancelSession = vi.mocked(cancelSession);

function makeSession(overrides: Partial<SessionDetailResponse> = {}): SessionDetailResponse {
  return {
    id: 'sess-1',
    alert_data: '{}',
    alert_type: 'test-alert',
    status: SESSION_STATUS.IN_PROGRESS,
    chain_id: 'chain-1',
    author: null,
    error_message: null,
    final_analysis: null,
    executive_summary: null,
    executive_summary_error: null,
    labels: null,
    fields: null,
    runbook_url: null,
    created_at: '2025-01-15T10:00:00Z',
    started_at: '2025-01-15T10:00:00Z',
    completed_at: null,
    duration_ms: null,
    chat_enabled: false,
    chat_id: null,
    chat_message_count: 0,
    total_stages: 1,
    completed_stages: 0,
    failed_stages: 0,
    has_parallel_stages: false,
    has_action_stages: false,
    actions_executed: null,
    input_tokens: 0,
    output_tokens: 0,
    total_tokens: 0,
    thinking_tokens: 0,
    cache_read_tokens: 0,
    cache_creation_tokens: 0,
    llm_interaction_count: 0,
    mcp_interaction_count: 0,
    current_stage_index: 0,
    current_stage_id: 'stage-1',
    stages: [],
    ...overrides,
  };
}

function renderHeader(session: SessionDetailResponse = makeSession()) {
  return render(
    <MemoryRouter>
      <SessionHeader session={session} />
    </MemoryRouter>,
  );
}

describe('SessionHeader token summary', () => {
  it('shows cache and thinking counts when they are non-zero', () => {
    renderHeader(makeSession({
      total_tokens: 2_600_000,
      input_tokens: 1_700_000,
      output_tokens: 56_000,
      cache_read_tokens: 800_000,
      cache_creation_tokens: 20_000,
      thinking_tokens: 24_000,
    }));

    expect(screen.getByText('2.6M')).toBeInTheDocument();
    expect(screen.getByText('1.7M')).toBeInTheDocument();
    expect(screen.getByText('56.0K')).toBeInTheDocument();
    expect(screen.getByText('800.0K')).toBeInTheDocument();
    expect(screen.getByText('20.0K')).toBeInTheDocument();
    expect(screen.getByText('24.0K')).toBeInTheDocument();
    expect(screen.getByText('cache read')).toBeInTheDocument();
    expect(screen.getByText('cache create')).toBeInTheDocument();
    expect(screen.getByText('thinking')).toBeInTheDocument();
  });

  it('hides cache and thinking when they are zero', () => {
    renderHeader(makeSession({
      total_tokens: 150,
      input_tokens: 100,
      output_tokens: 50,
    }));

    expect(screen.getByText('150')).toBeInTheDocument();
    expect(screen.queryByText('cache read')).not.toBeInTheDocument();
    expect(screen.queryByText('cache create')).not.toBeInTheDocument();
    expect(screen.queryByText('thinking')).not.toBeInTheDocument();
  });
});

describe('SessionHeader session fields', () => {
  it('shows stored fields with the labels', () => {
    renderHeader(makeSession({
      status: SESSION_STATUS.COMPLETED,
      labels: ['action'],
      fields: { hosts: ['node-17.example.internal'] },
    }));

    expect(screen.getByText('action')).toBeInTheDocument();
    expect(screen.getByTestId('session-field-hosts')).toHaveTextContent('node-17.example.internal');
  });

  it('shows no fields row when fields are null', () => {
    renderHeader(makeSession({ status: SESSION_STATUS.COMPLETED, fields: null }));
    expect(screen.queryByTestId('session-fields')).not.toBeInTheDocument();
  });
});

describe('SessionHeader cancel dialog', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockCancelSession.mockResolvedValue({ session_id: 'sess-1', message: 'cancelling' });
  });

  it('submits without a body when reason is empty', async () => {
    const user = userEvent.setup();
    renderHeader();

    await user.click(screen.getByRole('button', { name: 'Cancel session' }));
    await user.click(screen.getByRole('button', { name: 'CONFIRM CANCELLATION' }));

    expect(mockCancelSession).toHaveBeenCalledWith('sess-1', '');
  });

  it('submits the typed reason', async () => {
    const user = userEvent.setup();
    renderHeader();

    await user.click(screen.getByRole('button', { name: 'Cancel session' }));
    await user.type(screen.getByLabelText(/reason \(optional\)/i), 'duplicate alert');
    await user.click(screen.getByRole('button', { name: 'CONFIRM CANCELLATION' }));

    expect(mockCancelSession).toHaveBeenCalledWith('sess-1', 'duplicate alert');
  });

  it('disables confirm when the reason exceeds 500 runes', async () => {
    const user = userEvent.setup();
    renderHeader();

    await user.click(screen.getByRole('button', { name: 'Cancel session' }));
    const field = screen.getByLabelText(/reason \(optional\)/i);
    await user.click(field);
    field.focus();
    // paste a long string — typing 501 chars is too slow for userEvent
    await user.paste('a'.repeat(MAX_CANCEL_REASON_LENGTH + 1));

    expect(screen.getByRole('button', { name: 'CONFIRM CANCELLATION' })).toBeDisabled();
    expect(mockCancelSession).not.toHaveBeenCalled();
  });
});
