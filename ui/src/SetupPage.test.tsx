/** @vitest-environment jsdom */
// The setup wizard: a picker of agents, a preview that is the apply's own plan, and
// the installs table with its repair and remove. Everything goes through
// `usePluginContext().api` — reads on `get`, the wizard's writes on `post` — so the
// tests stub both per path and assert the paths and bodies the page sends. `fetch`
// is stubbed to throw: a component that went around the console's client fails here.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import { SetupPage } from './SetupPage';
import { PluginContext, get, pluginContext, post, put } from './testing/sdk';
import type {
  DreamingStatus,
  EligibilityResponse,
  MemorySettings,
  SetupOptionsResponse,
} from './api';

// One agent already wired and one not: the picker's status tag and the installs
// table both read off this pair, and the wizard's whole point — the difference
// between "wire" and "re-apply" — is the contrast between the two rows.
const OPTIONS: SetupOptionsResponse = {
  agents: [
    {
      id: 'a-1',
      name: 'Alpha',
      imageId: 'img-1',
      groupId: 'g-1',
      installed: true,
    },
    {
      id: 'a-2',
      name: 'Beta',
      imageId: 'img-2',
      groupId: 'g-1',
      installed: false,
    },
  ],
  pluginGroups: ['g-1'],
  installs: [
    {
      agentId: 'a-1',
      agentName: 'Alpha',
      groupId: 'g-1',
      imageId: 'img-1',
      addedMcpServer: true,
      addedSkill: true,
      addedGrant: true,
      wiredAt: '2026-10-20T08:00:00Z',
      lastReconcile: '2026-10-21T09:00:00Z',
    },
  ],
};

const PLAN = {
  ops: [
    {
      agentId: 'a-2',
      agentName: 'Beta',
      kind: 'mcpServer',
      name: 'plugin-memory',
      detail: 'Attach plugin-memory to image img-2.',
    },
    {
      agentId: 'a-2',
      agentName: 'Beta',
      kind: 'skill',
      name: 'memory-usage',
      detail: 'Grant the memory-usage skill to this agent.',
    },
  ],
  verdict: { blocking: [], warnings: [] },
};

let settingsBody: MemorySettings = { memoryAll: false, excluded: [] };
let eligibilityBody: EligibilityResponse = {
  ineligible: [],
  eligibleUnwired: 0,
  wired: 1,
};
// The dreaming status lists the agents that have a dreamer; none by default.
const NO_DREAMERS: DreamingStatus = {
  agents: [],
  nextRoundAt: null,
  currentRound: null,
};
const DREAMING_ALPHA: DreamingStatus = {
  agents: [
    {
      agentId: 'a-1',
      name: 'Alpha',
      state: 'idle',
      position: 0,
      since: null,
      lastRun: null,
    },
  ],
  nextRoundAt: null,
  currentRound: null,
};
let dreamingBody: DreamingStatus = NO_DREAMERS;

function stubApi(
  options: SetupOptionsResponse = OPTIONS,
  plan: unknown = PLAN,
): void {
  get.mockImplementation((path: string) =>
    path === '/setup/options'
      ? Promise.resolve(options)
      : path === '/setup/settings'
        ? Promise.resolve(settingsBody)
        : path === '/setup/eligibility'
          ? Promise.resolve(eligibilityBody)
          : path === '/setup/dreaming/status'
            ? Promise.resolve(dreamingBody)
            : Promise.reject(new Error(`unexpected api.get("${path}")`)),
  );
  post.mockImplementation((path: string, _body?: unknown) => {
    if (path === '/setup/plan') return Promise.resolve(plan);
    if (path === '/setup/apply')
      return Promise.resolve({
        ops: PLAN.ops,
        outcomes: [{ agentId: 'a-2', applied: PLAN.ops }],
      });
    if (path === '/setup/installs/a-1/repair')
      return Promise.resolve({ ops: [], outcomes: [] });
    if (path === '/setup/installs/a-1/remove')
      return Promise.resolve({
        removed: true,
        reverted: ['mcpServer plugin-memory', 'skill memory-usage'],
      });
    return Promise.reject(new Error(`unexpected api.post("${path}")`));
  });
}

function renderPage(): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider value={pluginContext()}>
      <SetupPage />
    </PluginContext.Provider>,
  );
}

// The picker row for an agent carries its id; the row's own button puts it in the
// basket. These tests pick by row so a click cannot land on another row's button.
function rowButton(name: string): HTMLButtonElement {
  const row = screen.getByText(name).closest('tr')!;
  return row.querySelector('button') as HTMLButtonElement;
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

beforeEach(() => {
  get.mockReset();
  post.mockReset();
  put.mockReset();
  settingsBody = { memoryAll: false, excluded: [] };
  eligibilityBody = { ineligible: [], eligibleUnwired: 0, wired: 1 };
  dreamingBody = NO_DREAMERS;
  vi.stubGlobal(
    'fetch',
    vi.fn(() => {
      throw new Error('the page must call the SDK api client, not fetch');
    }),
  );
});

describe('SetupPage', () => {
  it('loads the picker and the installs table in one read', async () => {
    stubApi();
    renderPage();

    expect(await screen.findByText('Alpha (a-1)')).toBeTruthy();
    expect(screen.getByText('Beta (a-2)')).toBeTruthy();
    expect(screen.getByText('wired')).toBeTruthy();
    expect(screen.getByText('not wired')).toBeTruthy();
    // The installs table shows the wiring with its dates and a clean drift.
    expect(screen.getByText('2026-10-20 08:00')).toBeTruthy();
    expect(screen.getByText('clean')).toBeTruthy();
    expect(get).toHaveBeenCalledTimes(1);
    expect(get.mock.calls[0][0]).toBe('/setup/options');
  });

  it('warns when the plugin may act for no group', async () => {
    stubApi({ ...OPTIONS, pluginGroups: [] });
    renderPage();

    const notice = await screen.findByRole('alert');
    // The warning names the plugin's own live view, so a console-vs-plugin
    // disagreement is visible without devtools.
    expect(notice.textContent).toContain('currently acting for 0 groups');
    expect(notice.textContent).toContain('Group Access');
  });

  it('says so when no agent sits in a group the plugin may act for', async () => {
    // The picker arrives pre-filtered: with the plugin acting for a group but no
    // agent in it, the empty picker names that state — not "the caller can read
    // none", which the filter makes the wrong explanation.
    stubApi({ ...OPTIONS, agents: [], installs: [] });
    renderPage();

    expect(
      await screen.findByText('No agents in a group the plugin may act for.'),
    ).toBeTruthy();
  });

  it('previews the pick and applies exactly it', async () => {
    stubApi();
    renderPage();
    await screen.findByText('Beta (a-2)');

    // Select the unwired agent through its row's button.
    fireEvent.click(rowButton('Beta (a-2)'));
    fireEvent.click(screen.getByRole('button', { name: 'Preview' }));

    // The preview shows the plan's own ops and reasons.
    expect(
      await screen.findByText('Attach plugin-memory to image img-2.'),
    ).toBeTruthy();
    expect(post).toHaveBeenCalledWith('/setup/plan', { agentIds: ['a-2'] });

    fireEvent.click(screen.getByRole('button', { name: 'Apply' }));
    await waitFor(() => {
      expect(post).toHaveBeenCalledWith('/setup/apply', { agentIds: ['a-2'] });
    });
    // The outcome names the agent, and the state is re-read after the write.
    expect(await screen.findByText(/a-2: 2 change\(s\) applied/)).toBeTruthy();
    expect(get).toHaveBeenCalledTimes(2);
  });

  it('refuses to apply a blocked preview', async () => {
    stubApi(OPTIONS, {
      ops: PLAN.ops,
      verdict: {
        blocking: [
          'Beta: the plugin may not act for group g-1. Grant it under Group Access.',
        ],
        warnings: [],
      },
    });
    renderPage();
    await screen.findByText('Beta (a-2)');

    fireEvent.click(rowButton('Beta (a-2)'));
    fireEvent.click(screen.getByRole('button', { name: 'Preview' }));

    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('Group Access');
    expect(screen.getByRole('button', { name: 'Apply' })).toHaveProperty(
      'disabled',
      true,
    );
    expect(
      post.mock.calls.filter((call) => call[0] === '/setup/apply'),
    ).toHaveLength(0);
  });

  it('says so when the pick needs no change', async () => {
    stubApi(OPTIONS, { ops: [], verdict: { blocking: [], warnings: [] } });
    renderPage();
    await screen.findByText('Beta (a-2)');

    fireEvent.click(rowButton('Beta (a-2)'));
    fireEvent.click(screen.getByRole('button', { name: 'Preview' }));

    expect(await screen.findByText(/Nothing to change/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Apply' })).toHaveProperty(
      'disabled',
      true,
    );
  });

  it('repairs a wiring from the installs table', async () => {
    stubApi();
    renderPage();
    await screen.findByText('Alpha (a-1)');

    fireEvent.click(screen.getByRole('button', { name: 'Repair' }));
    await waitFor(() => {
      // The table is re-read after the write.
      expect(get).toHaveBeenCalledTimes(2);
    });
    expect(post).toHaveBeenCalledWith('/setup/installs/a-1/repair', {});
  });

  it('removes a wiring from the installs table', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    stubApi();
    renderPage();
    await screen.findByText('Alpha (a-1)');

    fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => {
      expect(get).toHaveBeenCalledTimes(2);
    });
    expect(post).toHaveBeenCalledWith('/setup/installs/a-1/remove', {});
  });

  it("shows the backend's phrase when the state will not load", async () => {
    // The console's client rejects with the status and the phrase the backend
    // answered with — failureMessage passes that phrase through, which is what the
    // Notice must show.
    get.mockImplementation(() =>
      Promise.reject(
        Object.assign(new Error('hub unavailable'), { status: 503 }),
      ),
    );
    renderPage();

    const notice = await screen.findByRole('alert');
    expect(notice.textContent).toContain('hub unavailable');
    // The page is still up: the installs table says there is nothing to show.
    expect(
      screen.getByText('Nothing wired yet. Pick agents above and preview.'),
    ).toBeTruthy();
  });
});

function renderAs(isAdmin: boolean): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider
      value={pluginContext(undefined, {
        user: { sub: 'u-1', username: 'admin-user', isAdmin, groups: [] },
      })}
    >
      <SetupPage />
    </PluginContext.Provider>,
  );
}

function wiredRow(): HTMLElement {
  return screen.getByText('2026-10-20 08:00').closest('tr')!;
}

// buttonInRow waits for the named button inside one table row, so a click cannot land on
// the same-named button of another row or table.
function buttonInRow(
  row: HTMLElement,
  name: string,
): Promise<HTMLButtonElement> {
  return waitFor(() => {
    const found = Array.from(row.querySelectorAll('button')).find(
      (b) => b.textContent === name,
    );
    if (!found) throw new Error(`no ${name} in the row yet`);
    return found as HTMLButtonElement;
  });
}

describe('SetupPage dreaming is gone', () => {
  it('setup page no longer offers per-agent dreaming', async () => {
    stubApi();
    renderAs(true);
    await screen.findByText('Alpha (a-1)');
    await screen.findByRole('switch');
    expect(screen.queryByRole('columnheader', { name: 'Dreaming' })).toBeNull();
    expect(
      screen.queryByRole('button', { name: 'Turn on dreaming' }),
    ).toBeNull();
    expect(screen.queryByRole('button', { name: 'Turn on' })).toBeNull();
    expect(screen.queryByText('Start dreaming')).toBeNull();
    expect(get.mock.calls.map((c) => c[0])).not.toContain('/setup/dreaming');
  });
});

// -- memory for all agents ---------------------------------------------------------------

describe('SetupPage memory for all agents', () => {
  beforeEach(() => {
    put.mockImplementation((_path: string, body?: unknown) =>
      Promise.resolve({ ...settingsBody, ...(body as object) }),
    );
  });

  it('shows the switch state from settings and saves a toggle', async () => {
    settingsBody = { memoryAll: false, excluded: [] };
    stubApi();
    renderAs(true);
    const toggle = (await screen.findByRole('switch')) as HTMLInputElement;
    expect(toggle.checked).toBe(false);
    expect(screen.getByText(/it removes nothing/)).toBeTruthy();

    fireEvent.click(toggle);
    await waitFor(() =>
      expect(put).toHaveBeenCalledWith('/setup/settings', { memoryAll: true }),
    );
    // Settings and eligibility are re-read after the write.
    await waitFor(() =>
      expect(
        get.mock.calls.filter((c) => c[0] === '/setup/settings').length,
      ).toBe(2),
    );
    expect(
      get.mock.calls.filter((c) => c[0] === '/setup/eligibility').length,
    ).toBe(2);
  });

  it('lists ineligible agents with their reasons', async () => {
    eligibilityBody = {
      ineligible: [
        {
          agentId: 'x-1',
          name: 'Xi',
          groupId: 'g-1',
          reason: 'managed elsewhere',
          managedBy: 'other',
        },
        {
          agentId: 'x-2',
          name: 'Omi',
          groupId: 'g-9',
          reason: 'no group access',
        },
      ],
      eligibleUnwired: 0,
      wired: 1,
    };
    stubApi();
    renderAs(true);
    expect(await screen.findByText(/Not getting memory \(2\)/)).toBeTruthy();
    expect(screen.getByText('Xi')).toBeTruthy();
    expect(screen.getByText('managed elsewhere (other)')).toBeTruthy();
    expect(screen.getByText('no group access')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Include again' })).toBeNull();
  });

  it('exclude sends a delta, and include again sends one too', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    // A stored exclusion the page must never send back as part of a full list.
    settingsBody = {
      memoryAll: false,
      excluded: [{ agentId: 'x-9', name: 'Old' }],
    };
    stubApi();
    renderAs(true);
    await screen.findByText('Alpha (a-1)');

    // What the backend answers once the exclusion is saved. Set before the click:
    // the page reloads as soon as the PUT resolves, so swapping these after the
    // PUT is observed races that reload and can leave it reading the old state.
    settingsBody = {
      memoryAll: false,
      excluded: [{ agentId: 'a-1', name: 'Alpha' }],
    };
    eligibilityBody = {
      ineligible: [
        { agentId: 'a-1', name: 'Alpha', groupId: 'g-1', reason: 'excluded' },
      ],
      eligibleUnwired: 0,
      wired: 0,
    };
    fireEvent.click(await buttonInRow(wiredRow(), 'Exclude'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Exclude Alpha? It keeps its wiring, but the plugin refuses its memory calls from now on.',
    );
    await waitFor(() =>
      expect(put).toHaveBeenCalledWith('/setup/settings', {
        excludeAdd: ['a-1'],
      }),
    );

    fireEvent.click(
      await screen.findByRole('button', { name: 'Include again' }),
    );
    await waitFor(() =>
      expect(put).toHaveBeenLastCalledWith('/setup/settings', {
        excludeRemove: ['a-1'],
      }),
    );
  });

  it('does not exclude when the confirm is declined', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => false),
    );
    stubApi();
    renderAs(true);
    await screen.findByText('Alpha (a-1)');
    fireEvent.click(await buttonInRow(wiredRow(), 'Exclude'));
    expect(put).not.toHaveBeenCalled();
  });

  it('exclude from the agents picker before wiring', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    settingsBody = {
      memoryAll: true,
      excluded: [{ agentId: 'a-1', name: 'Alpha' }],
    };
    stubApi();
    renderAs(true);
    const betaRow = (await screen.findByText('Beta (a-2)')).closest('tr')!;
    fireEvent.click(await buttonInRow(betaRow, 'Exclude'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Exclude Beta? It keeps its wiring, but the plugin refuses its memory calls from now on.',
    );
    await waitFor(() =>
      expect(put).toHaveBeenCalledWith('/setup/settings', {
        excludeAdd: ['a-2'],
      }),
    );
    // An agent already excluded is not offered Exclude again in the picker.
    const alphaRow = screen.getByText('Alpha (a-1)').closest('tr')!;
    expect(
      Array.from(alphaRow.querySelectorAll('button')).map((b) => b.textContent),
    ).not.toContain('Exclude');
  });

  it('failed eligibility still shows settings', async () => {
    stubApi();
    const base = get.getMockImplementation()!;
    get.mockImplementation((path: string) =>
      path === '/setup/eligibility'
        ? Promise.reject(new Error('502 hub unavailable'))
        : base(path),
    );
    renderAs(true);
    const toggle = (await screen.findByRole('switch')) as HTMLInputElement;
    expect(toggle.checked).toBe(false);
    expect(
      await screen.findByText(/Could not load who is not getting memory/),
    ).toBeTruthy();
    expect(await buttonInRow(wiredRow(), 'Exclude')).toBeTruthy();
  });

  it('no exclude actions while settings failed', async () => {
    eligibilityBody = {
      ineligible: [
        { agentId: 'a-1', name: 'Alpha', groupId: 'g-1', reason: 'excluded' },
      ],
      eligibleUnwired: 0,
      wired: 1,
    };
    stubApi();
    const base = get.getMockImplementation()!;
    get.mockImplementation((path: string) =>
      path === '/setup/settings'
        ? Promise.reject(new Error('500 settings unavailable'))
        : base(path),
    );
    renderAs(true);
    await screen.findByText('Alpha (a-1)');
    expect(
      await screen.findByText(/Could not load the memory-for-all settings/),
    ).toBeTruthy();
    expect(screen.queryByRole('switch')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Exclude' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Include again' })).toBeNull();
  });

  it('warns that Remove also excludes while memory for all agents is on', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    settingsBody = { memoryAll: true, excluded: [] };
    stubApi();
    renderAs(true);
    await screen.findByRole('switch');
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Remove Alpha? Memory for all agents is on, so Alpha is also excluded — otherwise it would be wired again within minutes.',
    );
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/setup/installs/a-1/remove', {}),
    );
  });

  it('says the dreamer goes too when the agent dreams', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    dreamingBody = DREAMING_ALPHA;
    stubApi();
    renderAs(true);
    await screen.findByRole('switch');
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith('/setup/dreaming/status'),
    );
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Remove Alpha? Its dreamer is removed too.',
    );
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/setup/installs/a-1/remove', {}),
    );
  });

  it('says the dreamer goes too with memory for all agents on', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    settingsBody = { memoryAll: true, excluded: [] };
    dreamingBody = DREAMING_ALPHA;
    stubApi();
    renderAs(true);
    await screen.findByRole('switch');
    await waitFor(() =>
      expect(get).toHaveBeenCalledWith('/setup/dreaming/status'),
    );
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Remove Alpha? Memory for all agents is on, so Alpha is also excluded — otherwise it would be wired again within minutes. Its dreamer is removed too.',
    );
  });

  it('asks nothing about a dreamer the agent does not have', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    stubApi();
    renderAs(true);
    await screen.findByRole('switch');
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(window.confirm).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/setup/installs/a-1/remove', {}),
    );
  });

  it('removes without the dreamer sentence when the dreaming status cannot be read', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    settingsBody = { memoryAll: true, excluded: [] };
    stubApi();
    const base = get.getMockImplementation()!;
    get.mockImplementation((path: string) =>
      path === '/setup/dreaming/status'
        ? Promise.reject(new Error('503 dreaming unavailable'))
        : base(path),
    );
    renderAs(true);
    await screen.findByRole('switch');
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(window.confirm).toHaveBeenCalledWith(
      'Remove Alpha? Memory for all agents is on, so Alpha is also excluded — otherwise it would be wired again within minutes.',
    );
  });

  it('does not remove when that confirm is declined', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => false),
    );
    settingsBody = { memoryAll: true, excluded: [] };
    stubApi();
    renderAs(true);
    await screen.findByRole('switch');
    fireEvent.click(await buttonInRow(wiredRow(), 'Remove'));
    expect(post).not.toHaveBeenCalledWith('/setup/installs/a-1/remove', {});
  });

  it('shows a non-admin none of it and never reads the settings routes', async () => {
    stubApi();
    renderAs(false);
    await screen.findByText('Alpha (a-1)');
    expect(screen.queryByRole('switch')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Exclude' })).toBeNull();
    const paths = get.mock.calls.map((c) => c[0]);
    expect(paths).not.toContain('/setup/settings');
    expect(paths).not.toContain('/setup/eligibility');
    expect(paths).not.toContain('/setup/dreaming/status');
  });
});
