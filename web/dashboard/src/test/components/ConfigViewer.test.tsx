import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import type { SystemConfigResponse } from '../../types/system';

vi.mock('../../services/api.ts', () => ({
  getSystemConfig: vi.fn(),
  getSystemConfigSkill: vi.fn(),
  handleAPIError: (err: unknown) =>
    err instanceof Error ? err.message : 'An unexpected error occurred',
}));

import { getSystemConfig } from '../../services/api';
import { ConfigViewer } from '../../components/system/ConfigViewer';

const mockGetSystemConfig = vi.mocked(getSystemConfig);

function makeConfig(
  promptCachingEnabled: boolean,
  extra?: Partial<SystemConfigResponse>,
): SystemConfigResponse {
  return {
    defaults: null,
    queue: null,
    system: {
      allowed_ws_origins: [],
      prompt_caching: { enabled: promptCachingEnabled },
    },
    fallback_lists: {},
    label_maps: {},
    field_sets: {},
    agents: {},
    chains: {},
    mcp_servers: {},
    llm_providers: {},
    skills: {},
    ...extra,
  };
}

describe('ConfigViewer prompt caching', () => {
  it('extracts prompt_caching.enabled from System', async () => {
    mockGetSystemConfig.mockResolvedValue(makeConfig(true));
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('System'));
    expect(await screen.findByText('Prompt caching')).toBeInTheDocument();
    expect(screen.getByText('true')).toBeInTheDocument();
  });

  it('shows enabled false when the kill switch is off', async () => {
    mockGetSystemConfig.mockResolvedValue(makeConfig(false));
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('System'));
    expect(await screen.findByText('Prompt caching')).toBeInTheDocument();
    expect(screen.getByText('false')).toBeInTheDocument();
  });
});

describe('ConfigViewer fallback lists', () => {
  it('shows a catalog name under Fallback lists', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        fallback_lists: {
          premium: [{ llm_provider: 'claude-opus', llm_backend: 'langchain' }],
        },
      }),
    );
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('Fallback lists'));
    expect(await screen.findByText('premium')).toBeInTheDocument();
  });
});

describe('ConfigViewer structured snippets', () => {
  it('renders nested config blocks as colourised YAML', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        fallback_lists: {
          premium: [{ llm_provider: 'claude-opus', llm_backend: 'langchain' }],
        },
      }),
    );
    const user = userEvent.setup();
    const { container } = render(<ConfigViewer />);

    await user.click(await screen.findByText('Fallback lists'));
    expect(await screen.findByText('premium')).toBeInTheDocument();
    expect(container.querySelector('.yaml-key')).not.toBeNull();
    expect(container.querySelector('.yaml-string')).not.toBeNull();
    expect(container.querySelector('.json-custom-container')).toBeNull();
  });
});

describe('ConfigViewer LLM providers', () => {
  it('shows reasoning_effort when the API sends it', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        llm_providers: {
          'gemini-3.8-flash': {
            type: 'google',
            model: 'gemini-3.8-flash',
            reasoning_effort: 'high',
          },
        },
      }),
    );
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('LLM Providers'));
    expect(await screen.findByText('reasoning_effort')).toBeInTheDocument();
    expect(screen.getByText('high')).toBeInTheDocument();
  });

  it('hides reasoning_effort when the API omits it', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        llm_providers: {
          legacy: {
            type: 'openai',
            model: 'gpt-5.2',
          },
        },
      }),
    );
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('LLM Providers'));
    expect(await screen.findByText('gpt-5.2')).toBeInTheDocument();
    expect(screen.queryByText('reasoning_effort')).not.toBeInTheDocument();
  });
});

describe('ConfigViewer label maps', () => {
  it('shows a catalog name under Label maps', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        label_maps: {
          builtin: {
            multi: false,
            instructions: 'Apply at most one label.',
            labels: [{ label: 'watch', description: 'Look again if it persists.' }],
          },
        },
      }),
    );
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('Label maps'));
    expect(await screen.findByText('builtin')).toBeInTheDocument();
  });
});

describe('ConfigViewer field sets', () => {
  it('shows a field set catalog entry and the chain selector', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        field_sets: {
          incident: {
            fields: [{ name: 'hosts', description: 'Affected hosts.', max_values: 10 }],
          },
        },
        chains: {
          'incident-chain': { alert_types: ['pod-crash'], stages: [], field_set: 'incident' },
        },
      }),
    );
    const user = userEvent.setup();
    const { container } = render(<ConfigViewer />);

    await user.click(await screen.findByText('Field sets'));
    await waitFor(() => expect(container).toHaveTextContent('Affected hosts.'));

    await user.click(screen.getByText('incident-chain'));
    expect(await screen.findByText('field_set')).toBeInTheDocument();
  });
});

describe('ConfigViewer chains', () => {
  it('shows a chain post_investigation block', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        chains: {
          'incident-chain': {
            alert_types: ['pod-crash'],
            stages: [],
            post_investigation: [
              { name: 'file-ticket', agent: 'TicketFiler', min_score: 60, include_investigation: false },
            ],
          },
        },
      }),
    );
    const user = userEvent.setup();
    const { container } = render(<ConfigViewer />);

    await user.click(await screen.findByText('incident-chain'));
    expect(await screen.findByText('post_investigation')).toBeInTheDocument();
    expect(container).toHaveTextContent('file-ticket');
    expect(container).toHaveTextContent('TicketFiler');
  });

  it('omits the post_investigation block when the chain has no entries', async () => {
    mockGetSystemConfig.mockResolvedValue(
      makeConfig(true, {
        chains: { 'incident-chain': { alert_types: ['pod-crash'], stages: [] } },
      }),
    );
    const user = userEvent.setup();
    render(<ConfigViewer />);

    await user.click(await screen.findByText('incident-chain'));
    expect(await screen.findByText('alert_types')).toBeInTheDocument();
    expect(screen.queryByText('post_investigation')).not.toBeInTheDocument();
  });
});
