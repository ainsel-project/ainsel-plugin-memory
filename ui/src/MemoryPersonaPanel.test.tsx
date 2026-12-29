/** @vitest-environment jsdom */
// The persona slot: which of the agents that run with this persona actually reach
// their memory. Like every view in this plugin it renders inside the mock SDK's
// `PluginContext.Provider` with a fake `api` — the console wraps a slot the same way
// it wraps a page — so the request is asserted as `api.get(path)`, the plugin's own
// path, and `fetch` is stubbed to throw so a component that went around the
// console's client fails here rather than hanging.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';
import { MemoryPersonaPanel } from './MemoryPersonaPanel';
import { PluginContext, get, pluginContext } from './testing/sdk';
import type { AgentSummary, PersonaSummaryResponse } from './api';

// Two agents of one persona, as the route answers them. The route builds its list in
// the hub's order (visibleInOrder keeps the order it asked in), so the first row here
// is the agent the hub named first — the panel that re-sorted what it was given would
// be making a claim about order the route never made. The second has never used
// memory: a row of zeros and a null last use, which is "never", not "unknown".
const ACTIVE: AgentSummary = {
  agent: 'a-5950e4c3',
  name: '',
  searches: 12,
  stores: 3,
  lists: 1,
  lastUsed: '2026-10-20T09:16:41Z',
};

const UNUSED: AgentSummary = {
  agent: 'a-b626d516',
  name: '',
  searches: 0,
  stores: 0,
  lists: 0,
  lastUsed: null,
};

const SUMMARY: PersonaSummaryResponse = {
  persona: 'p-1',
  agents: [ACTIVE, UNUSED],
};

// The persona summary is the only route this panel asks for; anything else rejects
// with its path in the message, so a stray or malformed call fails loudly.
function stubSummary(response: PersonaSummaryResponse): void {
  get.mockImplementation((path: string) => {
    if (path === '/personas/p-1/summary') return Promise.resolve(response);
    return Promise.reject(new Error(`unexpected api.get("${path}")`));
  });
}

// The agent ids in the order the register drew them, top row first.
function agentRows(): string[] {
  const table = screen.getByTestId('register-table');
  return Array.from(table.querySelectorAll('tbody tr')).map(
    (row) => row.querySelector('td:nth-child(2)')?.textContent ?? '',
  );
}

function renderPanel(): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider value={pluginContext()}>
      <MemoryPersonaPanel personaId="p-1" />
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

describe('MemoryPersonaPanel', () => {
  it("names each row by the agent's display name, falling back to its id", async () => {
    stubSummary({
      ...SUMMARY,
      agents: [{ ...ACTIVE, name: 'apps-refiner' }, UNUSED],
    });

    renderPanel();
    await screen.findByText('apps-refiner');
    // The unnamed agent keeps its id, so a row never goes blank.
    expect(screen.getByText('a-b626d516')).toBeDefined();
    expect(screen.queryByText('a-5950e4c3')).toBeNull();
  });

  it("asks for the persona's summary at the plugin's own path", async () => {
    stubSummary(SUMMARY);

    renderPanel();
    await screen.findByText('a-5950e4c3');

    // The persona's id goes into the path, not into the query, and nothing precedes
    // it: the client the console hands over is already bound to
    // /api/v1/plugins/memory/api. The empty query is the window this panel did not
    // ask to narrow.
    expect(get).toHaveBeenCalledWith('/personas/p-1/summary', { query: {} });
    // A slot the console renders beside the persona's own tabs still says what it is:
    // the panel's title is the heading every later view here is found by.
    expect(screen.getByRole('heading', { name: 'Memory' })).toBeDefined();
  });

  it('shows one row per agent, with the counts the route answered', async () => {
    stubSummary(SUMMARY);

    renderPanel();
    await screen.findByText('a-5950e4c3');

    expect(screen.getByText('Searches')).toBeDefined();
    expect(screen.getByText('Stores')).toBeDefined();
    expect(screen.getByText('Lists')).toBeDefined();
    expect(screen.getByText('Last use')).toBeDefined();
    expect(screen.getByText('12')).toBeDefined();
    expect(screen.getByText('3')).toBeDefined();
    expect(screen.getByText('1')).toBeDefined();
    expect(screen.getByText('2026-10-20 09:16')).toBeDefined();
  });

  it('keeps the agents in the order the route answered them', async () => {
    // The hub's order is the answer: which agents use a persona, and in what order
    // the hub lists them. Sorting by count here would make an ordering claim the
    // route never made.
    stubSummary(SUMMARY);

    renderPanel();
    await screen.findByText('a-5950e4c3');

    expect(agentRows()).toEqual(['a-5950e4c3', 'a-b626d516']);
  });

  it('has a name for an agent that never used memory', async () => {
    // Zeros and an em dash: an agent attached to the persona but never searching,
    // storing or listing is a fact about that agent, not a gap in the answer.
    stubSummary({ persona: 'p-1', agents: [UNUSED] });

    renderPanel();
    await screen.findByText('a-b626d516');

    expect(screen.getByText('—')).toBeDefined();
  });

  it('says whose panel it is when no agent uses the persona', async () => {
    // The route echoes the persona back for exactly this: an empty list that still
    // says whose it is. A persona with no agents and a persona that does not exist
    // answer the same way, so the wording says nothing about which.
    stubSummary({ persona: 'p-1', agents: [] });

    renderPanel();
    const empty = await screen.findByTestId('register-table-empty');
    expect(empty.textContent).toContain('p-1');
    expect(empty.textContent).toContain('no agent');
  });

  it('names the hub when the route answers 502, inside the panel', async () => {
    // Which agents use a persona, and which of them this caller may read, are both the hub's
    // answers: the 502 this route can give is the hub's, and mem0 is not in it at all. The
    // panel says the store that failed and leaves the rest of the persona's page standing — a
    // throw would land in the console's boundary instead.
    get.mockImplementation(() => {
      return Promise.reject(
        Object.assign(new Error('hub unavailable'), { status: 502 }),
      );
    });

    renderPanel();
    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('hub unavailable');
    expect(notice.textContent).not.toContain('mem0 unreachable');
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
});
