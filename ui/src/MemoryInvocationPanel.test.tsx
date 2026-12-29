/** @vitest-environment jsdom */
// The invocation slot: what one run searched for, stored and listed. Like every
// view in this plugin it is rendered inside the mock SDK's
// `PluginContext.Provider` with a fake `api` — the console wraps a slot the same
// way it wraps a page — so the request is asserted as `api.get(path)`, the
// plugin's own path, and `fetch` is stubbed to throw so a component that went
// around the console's client fails here rather than hanging.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { MemoryInvocationPanel } from './MemoryInvocationPanel';
import { PluginContext, get, pluginContext } from './testing/sdk';
import type {
  ActivityEntry,
  ActivityResponse,
  DreamChange,
  ChangesResponse,
} from './api';

// Two calls the plugin logged itself: a search that found two things and a store.
// `at` is the RFC3339 an activity row goes out with.
const SEARCH: ActivityEntry = {
  id: 7,
  agent: 'a-1',
  invocationId: 'inv-1',
  tool: 'search_memories',
  text: 'deploy environment',
  resultCount: 2,
  ok: true,
  error: '',
  at: '2026-10-20T09:14:05Z',
};

const STORE: ActivityEntry = {
  id: 8,
  agent: 'a-1',
  invocationId: 'inv-1',
  tool: 'add_memory',
  text: 'Deploys go to prod-us-east',
  resultCount: 0,
  ok: true,
  error: '',
  at: '2026-10-20T09:16:41Z',
};

// A call reconstructed from the transcript: id 0, because no activity row is
// behind it, and the tool name the old mem0 MCP server answered to.
const FROM_TRANSCRIPT: ActivityEntry = {
  id: 0,
  agent: 'a-1',
  invocationId: 'inv-1',
  tool: 'mem0_search_memories',
  text: 'staging region',
  resultCount: 1,
  ok: true,
  error: '',
  at: '2026-10-19T18:02:00Z',
};

const PLUGIN_RUN: ActivityResponse = {
  source: 'plugin',
  entries: [SEARCH, STORE],
};
const TRANSCRIPT_RUN: ActivityResponse = {
  source: 'transcript',
  entries: [FROM_TRANSCRIPT],
};

// A call the log recorded as failed: the attempt is the fact, the count is not.
const FAILED: ActivityEntry = {
  id: 9,
  agent: 'a-1',
  invocationId: 'inv-1',
  tool: 'search_memories',
  text: 'release checklist',
  resultCount: 0,
  ok: false,
  error: 'mem0 unreachable',
  at: '2026-10-20T11:45:00Z',
};

// The activity route is the only one this panel asks for; anything else rejects
// with its path in the message, so a stray or malformed call fails loudly.
function stubActivity(
  response: ActivityResponse,
  changes: ChangesResponse = { changes: [] },
): void {
  get.mockImplementation((path: string) => {
    if (path === '/invocations/inv-1/activity')
      return Promise.resolve(response);
    if (path === '/invocations/inv-1/changes') return Promise.resolve(changes);
    return Promise.reject(new Error(`unexpected api.get("${path}")`));
  });
}

function renderPanel(): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider value={pluginContext()}>
      <MemoryInvocationPanel invocationId="inv-1" agentName="a-1" />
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

describe('MemoryInvocationPanel', () => {
  it("asks the console's client for this run's activity and lists each call", async () => {
    stubActivity(PLUGIN_RUN);

    renderPanel();
    await screen.findByText('deploy environment');

    // The plugin's own path with the run's id in it and nothing before it: the
    // client the console hands over is already bound to /api/v1/plugins/memory/api.
    expect(get).toHaveBeenCalledWith('/invocations/inv-1/activity');

    expect(
      screen.getByRole('columnheader', { name: 'Query or content' }),
    ).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'Results' })).toBeDefined();
    expect(screen.getByText('search_memories')).toBeDefined();
    expect(screen.getByText('Deploys go to prod-us-east')).toBeDefined();
    expect(screen.getByText('2')).toBeDefined();
    expect(screen.getByText('2026-10-20 09:14')).toBeDefined();
  });

  it('labels a run read from the transcript', async () => {
    stubActivity(TRANSCRIPT_RUN);

    renderPanel();
    await screen.findByText('staging region');

    // Review focus 5: a run from before this plugin left no rows of its own, and
    // the panel has to say that what it shows was reconstructed from the run's
    // transcript — an operator who read it as the plugin's own log would be
    // trusting the wrong evidence.
    expect(screen.getByText('from transcript')).toBeDefined();
    expect(screen.getByText('mem0_search_memories')).toBeDefined();
  });

  it('does not label a run the plugin logged itself as coming from the transcript', async () => {
    stubActivity(PLUGIN_RUN);

    renderPanel();
    await screen.findByText('deploy environment');

    expect(screen.queryByText('from transcript')).toBeNull();
  });

  it("names the run's agent when there is nothing to list", async () => {
    // The slot hands over the agent's id as well as the run's, and the empty
    // answer is where it earns its place: "no memory use" is a statement about
    // this agent, not just about the run.
    stubActivity({ source: 'plugin', entries: [] });

    renderPanel();
    const empty = await screen.findByTestId('register-table-empty');
    expect(empty.textContent).toContain('a-1 used no memory in this run');
  });

  it('keeps a failed call in the list without claiming it found nothing', async () => {
    // The row is the evidence that the call happened; its count is unknown, and a
    // 0 there would read as "searched, found nothing" — a different claim.
    stubActivity({ source: 'plugin', entries: [FAILED] });

    renderPanel();
    await screen.findByText('release checklist');

    expect(screen.getByRole('img', { name: 'failed' })).toBeDefined();
    expect(screen.getByText('mem0 unreachable')).toBeDefined();
    expect(screen.getByText('—')).toBeDefined();
    expect(screen.queryByText('0')).toBeNull();
  });

  it('names the hub when the activity route answers 502, inside the panel', async () => {
    // The only 502 this route can answer with is the hub's: the run's rows are the plugin's
    // own log, and the agent behind them is the hub's fact. Saying "mem0 unreachable" here
    // would name a store this route never asks, at the moment an operator is working out
    // which of the two is down.
    get.mockImplementation(() => {
      return Promise.reject(
        Object.assign(new Error('hub unavailable'), { status: 502 }),
      );
    });

    renderPanel();
    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('hub unavailable');
    expect(notice.textContent).not.toContain('mem0 unreachable');
    // The failure stays inside the slot: a throw would land in the console's
    // error boundary and take the rest of the run's page with it.
    expect(screen.getByTestId('panel')).toBeDefined();
  });

  it('shows what the backend said for a failure that is not a 502', async () => {
    get.mockImplementation(() => {
      return Promise.reject(
        Object.assign(new Error('activity log unavailable'), { status: 503 }),
      );
    });

    renderPanel();
    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('activity log unavailable');
    expect(notice.textContent).not.toContain('mem0 unreachable');
  });

  it('renders dream changes grouped with before/after', async () => {
    const change = (over: Partial<DreamChange>): DreamChange => ({
      id: 1,
      dreamer: 'a-dreamer',
      target: 'a-1',
      invocationId: 'inv-1',
      tool: 'update_memory',
      memoryId: 'm1',
      before: '',
      after: '',
      reason: '',
      at: '2026-10-20T03:00:00Z',
      ...over,
    });
    stubActivity(PLUGIN_RUN, {
      changes: [
        change({
          id: 1,
          tool: 'merge_memories',
          memoryId: 'm1',
          before: 'Deploys on Fridays',
          after: 'Deploys on Fridays to prod',
          reason: 'same fact twice',
        }),
        change({
          id: 2,
          tool: 'merge_memories',
          memoryId: 'm2',
          before: 'We deploy Fridays',
          after: '',
          reason: 'same fact twice',
        }),
        change({
          id: 3,
          tool: 'update_memory',
          memoryId: 'm3',
          before: 'region eu',
          after: 'Region is eu-west-1',
          reason: 'too vague',
        }),
        change({
          id: 4,
          tool: 'delete_memories',
          memoryId: 'm4',
          before: 'Uses Jenkins',
          after: '',
          reason: 'migrated to CI',
        }),
      ],
    });

    renderPanel();
    await screen.findByText('Dream changes');

    expect(get).toHaveBeenCalledWith('/invocations/inv-1/changes');
    expect(screen.getByRole('heading', { name: 'Merged (2)' })).toBeDefined();
    expect(
      screen.getByRole('heading', { name: 'Sharpened (1)' }),
    ).toBeDefined();
    expect(
      screen.getByRole('heading', { name: 'Forgotten (1)' }),
    ).toBeDefined();
    expect(screen.getAllByText('same fact twice')).toHaveLength(2);
    expect(screen.getByText('too vague')).toBeDefined();
    expect(screen.getByText('migrated to CI')).toBeDefined();

    // The before/after sits behind an expander; open the sharpened one.
    const sharpened = screen
      .getByText('too vague')
      .closest('details') as HTMLDetailsElement;
    expect(sharpened).not.toBeNull();
    fireEvent.click(sharpened.querySelector('summary') as HTMLElement);
    expect(sharpened.textContent).toContain('region eu');
    expect(sharpened.textContent).toContain('Region is eu-west-1');
  });

  it('shows no dream section when the run changed nothing', async () => {
    stubActivity(PLUGIN_RUN);
    renderPanel();
    await screen.findByText('deploy environment');
    expect(screen.queryByText('Dream changes')).toBeNull();
  });
});
