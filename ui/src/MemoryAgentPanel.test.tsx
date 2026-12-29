import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
} from '@testing-library/react';
import { MemoryAgentPanel } from './MemoryAgentPanel';
import { PluginContext, get, pluginContext } from './testing/sdk';
import type { EligibilityResponse, Memory, MemoriesResponse } from './api';

function memory(id: string, text: string): Memory {
  return {
    id,
    agent: 'a-1',
    memory: text,
    score: null,
    createdAt: '2026-10-20T09:00:00Z',
    updatedAt: null,
    recalls: 0,
    lastRecalledAt: null,
  };
}

function answer(memories: Memory[]): MemoriesResponse {
  return { agent: 'a-1', memories, recallTrackingSince: null };
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

// stub answers /memories with whatever `memories` returns for the query it was asked,
// and /setup/eligibility with `eligibility` (or a refusal when it is undefined).
function stub(
  memories: (query: Record<string, string>) => MemoriesResponse,
  eligibility?: EligibilityResponse,
): void {
  get.mockImplementation(
    (path: string, init?: { query?: Record<string, string> }) => {
      if (path === '/memories')
        return Promise.resolve(memories(init?.query ?? {}));
      if (path === '/setup/eligibility' && eligibility)
        return Promise.resolve(eligibility);
      return Promise.reject(new Error(`unexpected api.get("${path}")`));
    },
  );
}

function renderPanel(isAdmin = false) {
  const base = pluginContext();
  return render(
    <PluginContext.Provider
      value={{ ...base, user: { ...base.user, isAdmin } }}
    >
      <MemoryAgentPanel agentName="a-1" />
    </PluginContext.Provider>,
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

beforeEach(() => {
  get.mockReset();
  vi.stubGlobal(
    'fetch',
    vi.fn(() => {
      throw new Error('the panel must call the SDK api client, not fetch');
    }),
  );
});

describe('MemoryAgentPanel', () => {
  it("lists the slot's agent's memories through /memories", async () => {
    stub(() => answer([memory('m-1', 'Prefers squash merges')]));
    renderPanel();

    await screen.findByText('Prefers squash merges');
    expect(get).toHaveBeenCalledWith('/memories', {
      query: { agent: 'a-1', limit: '20' },
    });
    expect(screen.getByRole('heading', { name: 'Memory' })).toBeDefined();
  });

  it('searches with q and says when nothing matched', async () => {
    stub((query) =>
      query.q === 'deploy' ? answer([]) : answer([memory('m-1', 'Something')]),
    );
    renderPanel();
    await screen.findByText('Something');

    fireEvent.change(screen.getByLabelText('Search memories'), {
      target: { value: 'deploy' },
    });
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));

    await screen.findByText('Nothing matched “deploy”.');
    expect(get).toHaveBeenCalledWith('/memories', {
      query: { agent: 'a-1', q: 'deploy', limit: '20' },
    });
  });

  it('asks for the next page when the first one is full', async () => {
    const page = (n: number) =>
      Array.from({ length: n }, (_, i) => memory(`m-${i}`, `fact ${i}`));
    stub((query) => answer(page(Math.min(Number(query.limit), 25))));
    renderPanel();

    fireEvent.click(await screen.findByRole('button', { name: 'Show more' }));
    await screen.findByText('fact 24');
    expect(get).toHaveBeenCalledWith('/memories', {
      query: { agent: 'a-1', limit: '40' },
    });
    // 25 of a possible 40: that is everything, so there is no further page to offer.
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
  });

  it('tells an admin why an agent without memories gets none', async () => {
    stub(() => answer([]), {
      ineligible: [
        {
          agentId: 'a-1',
          name: 'ops',
          groupId: 'g-1',
          reason: 'no group access',
        },
      ],
      eligibleUnwired: 0,
      wired: 3,
    });
    renderPanel(true);

    await screen.findByText(
      "This agent does not get memory: the plugin has no access to the agent's group.",
    );
  });

  it('does not ask eligibility for a caller who is not an admin', async () => {
    stub(() => answer([]));
    renderPanel(false);

    await screen.findByText('This agent has no memories yet.');
    expect(get).not.toHaveBeenCalledWith('/setup/eligibility');
  });

  it('clears stale agent rows and ignores late responses', async () => {
    const first = deferred<MemoriesResponse>();
    const second = deferred<MemoriesResponse>();
    const third = deferred<MemoriesResponse>();
    get.mockImplementation((path, init) => {
      if (path !== '/memories') {
        return Promise.reject(new Error(`unexpected api.get("${path}")`));
      }
      switch (init?.query?.agent) {
        case 'a-1':
          return first.promise;
        case 'a-2':
          return second.promise;
        case 'a-3':
          return third.promise;
        default:
          return Promise.reject(new Error('unexpected agent'));
      }
    });
    const base = pluginContext();
    const panel = (agentName: string) => (
      <PluginContext.Provider value={base}>
        <MemoryAgentPanel agentName={agentName} />
      </PluginContext.Provider>
    );
    const { rerender } = render(panel('a-1'));

    await act(async () => {
      first.resolve(answer([memory('m-a', 'A memory')]));
      await first.promise;
    });
    await screen.findByText('A memory');

    rerender(panel('a-2'));
    expect(screen.queryByText('A memory')).toBeNull();
    expect(screen.getByText('Loading…')).toBeDefined();

    rerender(panel('a-3'));
    await act(async () => {
      third.resolve(answer([memory('m-c', 'C memory')]));
      await third.promise;
    });
    await screen.findByText('C memory');

    await act(async () => {
      second.resolve(answer([memory('m-b', 'B memory')]));
      await second.promise;
    });
    expect(screen.queryByText('B memory')).toBeNull();
    expect(screen.getByText('C memory')).toBeDefined();
  });

  it('shows a failed read as a notice, not a throw', async () => {
    get.mockImplementation(() =>
      Promise.reject(
        Object.assign(new Error('mem0 unavailable'), { status: 502 }),
      ),
    );
    renderPanel();

    await screen.findByText('Nothing loaded.');
    expect(
      screen.getByText(/mem0 unavailable|Could not load the memories/),
    ).toBeDefined();
  });
});
