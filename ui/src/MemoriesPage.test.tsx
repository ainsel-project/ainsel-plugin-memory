/** @vitest-environment jsdom */
// The memories page: an agent picker built from /summaries, a search box, and
// the selected agent's memories. Everything the page reads goes through
// `usePluginContext().api`, so every test renders it inside the mock SDK's
// `PluginContext.Provider` (as the console wraps a page) and asserts requests
// against the fake `api` handed to that provider — `api.get("/summaries")`,
// the plugin's own path, never one with the plugin id in it. `fetch` is stubbed
// to throw: a component that went around the console's client fails here
// instead of hanging on a network call that has no server behind it.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { MemoriesPage } from './MemoriesPage';
import { PluginContext, get, pluginContext } from './testing/sdk';
import type {
  SummaryAgent,
  Memory,
  MemoriesResponse,
  SummariesResponse,
} from './api';

// One agent with stored memories and one with activity but no stored memories:
// the page names the second `no memory use`, proving the mark comes from mem0
// rather than the activity counts.
const AGENTS: SummaryAgent[] = [
  {
    agent: 'a-1',
    name: '',
    searches: 3,
    stores: 1,
    lists: 2,
    lastUsed: '2026-10-21T09:00:00Z',
    memories: 2,
  },
  {
    agent: 'a-2',
    name: '',
    searches: 1,
    stores: 0,
    lists: 0,
    lastUsed: '2026-10-21T09:00:00Z',
    memories: 0,
  },
];

const SUMMARIES: SummariesResponse = { since: null, agents: AGENTS };

// A listed memory, not a searched one: score null, and both timestamps set.
const MEMORY: Memory = {
  id: 'm-1',
  agent: 'a-1',
  memory: 'Prefers pnpm workspaces',
  score: null,
  createdAt: '2026-10-20T08:30:00Z',
  updatedAt: '2026-10-21T10:15:00Z',
  recalls: 3,
  lastRecalledAt: '2026-10-22T07:45:00Z',
};

const memoriesBody: MemoriesResponse = {
  agent: 'a-1',
  memories: [MEMORY],
  recallTrackingSince: null,
};

// The api's answers per path. A path nobody stubbed rejects rather than
// resolving undefined: a stray or malformed call fails the test with its path
// in the message instead of a confusing render.
function stubApi(
  responses: Record<string, unknown>,
  failures: Record<string, Error> = {},
): void {
  get.mockImplementation((path: string) => {
    if (path in failures) return Promise.reject(failures[path]);
    if (path in responses) return Promise.resolve(responses[path]);
    return Promise.reject(new Error(`unexpected api.get("${path}")`));
  });
}

// The console's own wrapping: a page lives inside the plugin's context, and the
// context's `api` is the module's `get`/`post` mocks.
function renderPage(): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider value={pluginContext()}>
      <MemoriesPage />
    </PluginContext.Provider>,
  );
}

// Waiting for the picker's first option is waiting for the /summaries answer:
// until it arrives there is nothing to choose.
async function chooseAgent(value: string): Promise<void> {
  await screen.findByRole('option', { name: value });
  fireEvent.change(screen.getByLabelText('Agent'), { target: { value } });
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
      throw new Error('the page must call the SDK api client, not fetch');
    }),
  );
});

describe('MemoriesPage', () => {
  it('labels each agent with its display name, keeping the id as the value', async () => {
    stubApi({
      '/summaries': {
        since: null,
        agents: [
          { ...AGENTS[0], name: 'apps-refiner' },
          { ...AGENTS[1], name: 'ops-bot' },
        ],
      },
    });

    renderPage();
    const named = await screen.findByRole('option', { name: 'apps-refiner' });
    // The label is what the operator calls the agent; the value is still the id the
    // memories are filed under, so choosing it asks about the right agent.
    expect((named as HTMLOptionElement).value).toBe('a-1');
    expect(screen.getByRole('option', { name: /^ops-bot/ }).textContent).toBe(
      'ops-bot (no memory use)',
    );
    expect(screen.queryByRole('option', { name: 'a-1' })).toBeNull();
  });

  it("asks the console's client for /summaries and marks the agent without memories", async () => {
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': { agent: 'a-1', memories: [] },
    });

    renderPage();
    await screen.findByRole('option', { name: 'a-1' });

    // The plugin's own path with an empty query — the client prefixes it with
    // the console's base and the plugin id, nothing here does.
    expect(get).toHaveBeenCalledWith('/summaries', { query: {} });

    // Activity alone does not clear the mark: a-2 has a search in the activity
    // log but no memories in mem0. The agent with stored memories is unmarked.
    expect(screen.getByRole('option', { name: /^a-2/ }).textContent).toContain(
      'no memory use',
    );
    expect(
      screen.getByRole('option', { name: 'a-1' }).textContent,
    ).not.toContain('no memory use');

    // No agent chosen is no question asked: mem0 is not consulted for an agent
    // nobody picked.
    expect(get.mock.calls.some((call) => call[0] === '/memories')).toBe(false);
  });

  it("lists the selected agent's memories with content, created and updated", async () => {
    stubApi({ '/summaries': SUMMARIES, '/memories': memoriesBody });

    renderPage();
    await chooseAgent('a-1');

    await screen.findByText('Prefers pnpm workspaces');
    expect(get).toHaveBeenCalledWith('/memories', { query: { agent: 'a-1' } });

    expect(screen.getByRole('columnheader', { name: 'Content' })).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'Created' })).toBeDefined();
    expect(screen.getByRole('columnheader', { name: 'Updated' })).toBeDefined();
    expect(screen.getByText('2026-10-20 08:30')).toBeDefined();
    expect(screen.getByText('2026-10-21 10:15')).toBeDefined();
  });

  it('shows recall count and last recalled', async () => {
    const neverRecalled: Memory = {
      ...MEMORY,
      id: 'm-2',
      memory: 'Uses vitest',
      recalls: 0,
      lastRecalledAt: null,
    };
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': { agent: 'a-1', memories: [MEMORY, neverRecalled] },
    });

    renderPage();
    await chooseAgent('a-1');

    await screen.findByText('Prefers pnpm workspaces');
    expect(
      screen.getByRole('columnheader', { name: 'Recalled' }),
    ).toBeDefined();
    // The page dates a memory with formatInstant, so the recall time reads the same way.
    expect(screen.getByText('Recalled 3×')).toBeDefined();
    expect(screen.getByText('2026-10-22 07:45')).toBeDefined();
    expect(screen.getByText('Never recalled')).toBeDefined();
  });

  it('says a memory from before tracking was not recalled since, not never', async () => {
    const base: Memory = { ...MEMORY, recalls: 0, lastRecalledAt: null };
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': {
        agent: 'a-1',
        recallTrackingSince: '2026-10-21T00:00:00Z',
        memories: [
          {
            ...base,
            id: 'm-old',
            memory: 'Old memory',
            createdAt: '2026-10-20T08:30:00Z',
          },
          {
            ...base,
            id: 'm-undated',
            memory: 'Undated memory',
            createdAt: null,
          },
          {
            ...base,
            id: 'm-new',
            memory: 'New memory',
            createdAt: '2026-10-22T08:30:00Z',
          },
        ],
      },
    });

    renderPage();
    await chooseAgent('a-1');

    await screen.findByText('New memory');
    expect(
      screen.getAllByText('Not recalled since 2026-10-21 00:00'),
    ).toHaveLength(2);
    expect(screen.getAllByText('Never recalled')).toHaveLength(1);
  });

  it('renders an absent recalls field like zero', async () => {
    const { recalls: _recalls, ...bare } = MEMORY;
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': { agent: 'a-1', memories: [bare] },
    });

    renderPage();
    await chooseAgent('a-1');

    await screen.findByText('Prefers pnpm workspaces');
    expect(screen.queryByText(/undefined/)).toBeNull();
    expect(screen.getByText('Never recalled')).toBeDefined();
  });

  it('sends the search to /memories as agent and q, from the button and from Enter', async () => {
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': { agent: 'a-1', memories: [] },
    });

    renderPage();
    await chooseAgent('a-1');
    const box = await screen.findByLabelText('Search memories');

    fireEvent.change(box, { target: { value: 'pnpm' } });
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
    expect(get).toHaveBeenLastCalledWith('/memories', {
      query: { agent: 'a-1', q: 'pnpm' },
    });

    // Enter in the box is the same search the button runs: the text is what
    // operators reach for the keyboard on.
    fireEvent.change(box, { target: { value: 'workspaces' } });
    fireEvent.keyDown(box, { key: 'Enter' });
    expect(get).toHaveBeenLastCalledWith('/memories', {
      query: { agent: 'a-1', q: 'workspaces' },
    });
  });

  it('shows mem0 unreachable when a memory call answers 502', async () => {
    // The console's client rejects with an error carrying the status (its
    // ApiError); a mem0 that would not answer arrives as 502.
    const unreachable = Object.assign(new Error('mem0 unreachable'), {
      status: 502,
    });
    stubApi({ '/summaries': SUMMARIES }, { '/memories': unreachable });

    renderPage();
    await chooseAgent('a-1');

    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('mem0 unreachable');
    // The failure stays inside the page — a throw would land in the console's
    // error boundary and take the rest of the screen with it.
    expect(screen.getByLabelText('Agent')).toBeDefined();
  });

  it('shows what the backend said for a failure that is not a 502', async () => {
    const unavailable = Object.assign(new Error('activity log unavailable'), {
      status: 503,
    });
    stubApi({ '/summaries': SUMMARIES }, { '/memories': unavailable });

    renderPage();
    await chooseAgent('a-1');

    // The words the route answered with, asserted as text rather than as "a notice is here":
    // a notice with nothing in it passes an existence check and tells an operator nothing.
    // And it is not mem0 being blamed for a store that was never asked.
    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('activity log unavailable');
    expect(notice.textContent).not.toContain('mem0 unreachable');
  });

  it('says what it could not load when the failure brought no phrase', async () => {
    // A status with nothing to say: the page's own sentence is what the operator reads, and
    // it names which of the page's two reads failed — the picker's or the list's.
    const silent = Object.assign(new Error(''), { status: 503 });
    stubApi({ '/summaries': SUMMARIES }, { '/memories': silent });

    renderPage();
    await chooseAgent('a-1');

    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('Could not load the memories');
    expect(notice.textContent).not.toContain('mem0 unreachable');
  });

  it("clears the previous agent's rows when the next agent's read fails", async () => {
    // The bug this pins: choose a-1 and its memories appear; choose a-2 and that read fails.
    // The notice says the list could not be loaded — and the table beneath it still held
    // a-1's memories, a register that reads as the agent now selected and belongs to the one
    // selected before it. The panels clear their rows on a failed read; the page must too.
    get.mockImplementation(
      (path: string, init?: { query?: Record<string, string> }) => {
        if (path === '/summaries') return Promise.resolve(SUMMARIES);
        if (path === '/memories' && init?.query?.agent === 'a-1')
          return Promise.resolve(memoriesBody);
        if (path === '/memories') {
          return Promise.reject(
            Object.assign(new Error('mem0 unreachable'), { status: 502 }),
          );
        }
        return Promise.reject(new Error(`unexpected api.get("${path}")`));
      },
    );

    renderPage();
    await chooseAgent('a-1');
    expect(await screen.findByText('Prefers pnpm workspaces')).toBeDefined();

    // a-2 is the agent with no memory use, so its option is labelled as one.
    await screen.findByRole('option', { name: 'a-2 (no memory use)' });
    fireEvent.change(screen.getByLabelText('Agent'), {
      target: { value: 'a-2' },
    });

    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('mem0 unreachable');
    expect(screen.queryByText('Prefers pnpm workspaces')).toBeNull();
    // And the empty register says nothing loaded. Not "this agent has no memories yet": a
    // read that failed is not a fact about the agent.
    expect(screen.getByText('Nothing loaded.')).toBeDefined();
  });

  it('refetches the picker once when it is focused, and not on every keystroke', async () => {
    stubApi({
      '/summaries': SUMMARIES,
      '/memories': { agent: 'a-1', memories: [] },
    });

    renderPage();
    await screen.findByRole('option', { name: 'a-1' });
    const summariesCalls = () =>
      get.mock.calls.filter((call) => call[0] === '/summaries').length;
    expect(summariesCalls()).toBe(1);

    // Reaching for the picker is the moment freshness matters: the list the page
    // mounted with may be a snapshot of agents that have since been deleted.
    fireEvent.focus(screen.getByLabelText('Agent'));
    expect(summariesCalls()).toBe(2);

    // One ask per reach, not a storm: focusing again is the same single read,
    // and typing in the search box asks for nothing at all.
    fireEvent.focus(screen.getByLabelText('Agent'));
    fireEvent.keyDown(screen.getByLabelText('Search memories'), { key: 'a' });
    await screen.findByRole('option', { name: 'a-1' });
    expect(summariesCalls()).toBe(3);
  });

  it('drops a selection that left the picker and clears the table with it', async () => {
    // The stale-option bug: the page mounted while "a-1" existed, the agent was
    // deleted, and the operator reaches for the picker. The refresh answers
    // without it — and the page must not go on showing a-1's memories under a
    // picker that no longer offers a-1.
    let summaries = SUMMARIES;
    get.mockImplementation((path: string) => {
      if (path === '/summaries') return Promise.resolve(summaries);
      if (path === '/memories') return Promise.resolve(memoriesBody);
      return Promise.reject(new Error(`unexpected api.get("${path}")`));
    });

    renderPage();
    await chooseAgent('a-1');
    // Wait for the answer, not just the option: the picker's first read must have
    // landed before the refresh, or this tests a race rather than a prune.
    expect(await screen.findByText('Prefers pnpm workspaces')).toBeDefined();
    await screen.findByRole('option', { name: 'a-2 (no memory use)' });

    summaries = { since: null, agents: [AGENTS[1]] };
    fireEvent.focus(screen.getByLabelText('Agent'));

    // The gone agent is out of the options, the choice is back to empty, and its
    // rows are gone with it — an empty register, not another agent's history.
    // Wait on the state the refresh commits rather than on a fixed tick: the
    // refresh and the in-flight read are both promises, and which one lands first
    // is not something the assertion should depend on.
    await screen.findByText('Choose an agent to see its memories.');
    expect(screen.queryByRole('option', { name: /^a-1/ })).toBeNull();
    expect(screen.getByLabelText<HTMLSelectElement>('Agent').value).toBe('');
    expect(screen.queryByText('Prefers pnpm workspaces')).toBeNull();

    // And the pruned agent is never asked about again.
    expect(
      get.mock.calls.filter((call) => call[0] === '/memories').length,
    ).toBe(1);
  });

  it('stably puts agents with memories first and disables empty agents', async () => {
    const empty = (agent: string): SummaryAgent => ({
      ...AGENTS[1],
      agent,
      searches: 4,
      stores: 2,
      lists: 1,
      lastUsed: '2026-10-21T09:00:00Z',
      memories: 0,
    });
    const full = (agent: string): SummaryAgent => ({
      ...AGENTS[0],
      agent,
      searches: 0,
      stores: 0,
      lists: 0,
      lastUsed: null,
      memories: 1,
    });
    stubApi({
      '/summaries': {
        since: null,
        agents: [
          empty('empty-1'),
          full('full-1'),
          empty('empty-2'),
          full('full-2'),
        ],
      },
    });

    renderPage();
    await screen.findByRole('option', { name: 'full-1' });

    const select = screen.getByLabelText<HTMLSelectElement>('Agent');
    const values = Array.from(select.options)
      .filter((option) => option.value !== '')
      .map((option) => option.value);
    expect(values).toEqual(['full-1', 'full-2', 'empty-1', 'empty-2']);

    for (const value of ['full-1', 'full-2']) {
      const option = screen.getByRole('option', {
        name: value,
      }) as HTMLOptionElement;
      expect(option.disabled).toBe(false);
      expect(option.textContent).not.toContain('no memory use');
    }
    for (const value of ['empty-1', 'empty-2']) {
      const option = screen.getByRole('option', {
        name: `${value} (no memory use)`,
      }) as HTMLOptionElement;
      expect(option.disabled).toBe(true);
    }
  });

  it('keeps a selected agent selected when a refresh makes it empty', async () => {
    let summaries: SummariesResponse = {
      since: null,
      agents: [{ ...AGENTS[0], memories: 1 }, AGENTS[1]],
    };
    get.mockImplementation((path: string) => {
      if (path === '/summaries') return Promise.resolve(summaries);
      if (path === '/memories') return Promise.resolve(memoriesBody);
      return Promise.reject(new Error(`unexpected api.get("${path}")`));
    });

    renderPage();
    await chooseAgent('a-1');
    expect(await screen.findByText('Prefers pnpm workspaces')).toBeDefined();

    summaries = {
      since: null,
      agents: [
        { ...AGENTS[1], memories: 1 },
        { ...AGENTS[0], memories: 0 },
      ],
    };
    fireEvent.focus(screen.getByLabelText('Agent'));

    const option = (await screen.findByRole('option', {
      name: 'a-1 (no memory use)',
    })) as HTMLOptionElement;
    expect(option.disabled).toBe(true);
    expect(screen.getByLabelText<HTMLSelectElement>('Agent').value).toBe('a-1');
    expect(screen.getByText('Prefers pnpm workspaces')).toBeDefined();
  });

  it('keeps a selection a refresh still offers', async () => {
    // The other half: a refresh that changes the counts but keeps the agent is
    // not a reason to throw away the operator's choice and the rows they are reading.
    let summaries = SUMMARIES;
    get.mockImplementation((path: string) => {
      if (path === '/summaries') return Promise.resolve(summaries);
      if (path === '/memories') return Promise.resolve(memoriesBody);
      return Promise.reject(new Error(`unexpected api.get("${path}")`));
    });

    renderPage();
    await chooseAgent('a-1');
    expect(await screen.findByText('Prefers pnpm workspaces')).toBeDefined();

    summaries = {
      since: null,
      agents: [{ ...AGENTS[0], searches: 4 }, AGENTS[1]],
    };
    fireEvent.focus(screen.getByLabelText('Agent'));

    await screen.findByRole('option', { name: 'a-1' });
    expect(screen.getByLabelText<HTMLSelectElement>('Agent').value).toBe('a-1');
    expect(screen.getByText('Prefers pnpm workspaces')).toBeDefined();
  });
});
