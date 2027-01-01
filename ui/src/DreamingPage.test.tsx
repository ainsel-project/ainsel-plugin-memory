/** @vitest-environment jsdom */
// The Dreaming page: one setting, a queue, and what dreaming did. Everything goes
// through `usePluginContext().api`; the tests stub each route and assert the paths and
// bodies the page sends. The page names no dreamer agent or trigger anywhere.
import {
  afterAll,
  afterEach,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from 'vitest';
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import type { HttpClient } from '@ainsel/plugin-sdk';
import { DreamingPage } from './DreamingPage';
import { PluginContext, get, pluginContext, post, put } from './testing/sdk';
import type { DreamingMetrics, DreamingStatus, MemorySettings } from './api';

const SETTINGS: MemorySettings = {
  memoryAll: true,
  excluded: [],
  dreamingOn: true,
  provider: 'openai',
  model: 'gpt-x',
  customUrl: '',
  keySet: true,
  dreamingKeyConfigured: true,
  keyUnreadable: false,
  frequency: 'daily',
  startTime: '01:00', // 02:00 in Berlin in winter
  startWeekday: 0,
};

const STATUS: DreamingStatus = {
  agents: [
    {
      agentId: 'a-1',
      name: 'Alpha',
      state: 'dreaming',
      position: 0,
      since: '2026-01-15T01:30:00Z',
      lastRun: null,
    },
    {
      agentId: 'a-2',
      name: 'Beta',
      state: 'queued',
      position: 2,
      since: null,
      lastRun: {
        outcome: 'done',
        startedAt: '2026-01-14T01:00:00Z',
        endedAt: '2026-01-14T01:20:00Z',
        durationSeconds: 1205,
        invocationId: 'inv-9',
        eventId: 'evt-9',
      },
    },
  ],
  nextRoundAt: '2026-01-16T01:00:00Z',
  currentRound: { id: 3, startedAt: '2026-01-15T01:00:00Z', done: 1, total: 4 },
};

const METRICS: DreamingMetrics = {
  days: 3,
  totals: {
    runs: 7,
    merged: 11,
    sharpened: 5,
    forgotten: 2,
    timedOut: 1,
    failedToStart: 0,
  },
  nights: [
    { day: '2026-01-13', merged: 4, sharpened: 1, forgotten: 0 },
    { day: '2026-01-14', merged: 0, sharpened: 0, forgotten: 0 },
    { day: '2026-01-15', merged: 7, sharpened: 4, forgotten: 2 },
  ],
  agents: [
    {
      agentId: 'a-2',
      name: 'Beta',
      lastRun: {
        outcome: 'done',
        startedAt: '2026-01-14T01:00:00Z',
        endedAt: '2026-01-14T01:20:00Z',
        durationSeconds: 1205,
        invocationId: 'inv-9',
        eventId: 'evt-9',
      },
      memoriesNow: 40,
      memoryDelta: -3,
      merged: 6,
      sharpened: 2,
      forgotten: 1,
      forgetCap: 2,
      recalledShare: 0.25,
    },
  ],
};

let settings: MemorySettings;
const navigate = vi.fn();

function stub(): void {
  get.mockImplementation((path: string) => {
    if (path === '/setup/settings') return Promise.resolve(settings);
    if (path === '/setup/dreaming/status') return Promise.resolve(STATUS);
    if (path === '/setup/dreaming/metrics') return Promise.resolve(METRICS);
    return Promise.reject(new Error(`unexpected api.get("${path}")`));
  });
  post.mockImplementation((path: string) =>
    path === '/setup/dreaming/run'
      ? Promise.resolve({ queued: true })
      : Promise.reject(new Error(`unexpected api.post("${path}")`)),
  );
  put.mockImplementation((_path: string, body?: unknown) => {
    const { apiKey: _key, ...rest } = body as Record<string, unknown>;
    settings = {
      ...settings,
      ...rest,
      keySet: settings.keySet || _key !== undefined,
    } as MemorySettings;
    return Promise.resolve(settings);
  });
}

function renderPage(): ReturnType<typeof render> {
  return render(
    <PluginContext.Provider value={pluginContext(undefined, { navigate })}>
      <DreamingPage />
    </PluginContext.Provider>,
  );
}

// A small native-WebSocket stand-in: the page uses event listeners, not SDK
// internals, so these tests exercise the same subscription contract.
class FakeSocket {
  readyState = 0;
  close = vi.fn(() => {
    this.readyState = 3;
  });
  private listeners = new Map<string, Array<() => void>>();

  addEventListener(type: string, listener: () => void): void {
    const listeners = this.listeners.get(type) ?? [];
    listeners.push(listener);
    this.listeners.set(type, listeners);
  }

  emit(type: string): void {
    if (type === 'open') this.readyState = 1;
    if (type === 'close' || type === 'error') this.readyState = 3;
    for (const listener of this.listeners.get(type) ?? []) listener();
  }
}

function renderPageWithSocket(
  openWebSocket: (path: string) => WebSocket,
): ReturnType<typeof render> {
  const api = {
    get,
    post,
    put,
    delete: vi.fn(),
    openWebSocket,
  } as unknown as HttpClient;
  return render(
    <PluginContext.Provider value={pluginContext(api, { navigate })}>
      <DreamingPage />
    </PluginContext.Provider>,
  );
}

const statusCallCount = () =>
  get.mock.calls.filter(([path]) => path === '/setup/dreaming/status').length;

const originalTZ = process.env.TZ;
beforeAll(() => {
  process.env.TZ = 'Europe/Berlin';
});
afterAll(() => {
  if (originalTZ === undefined) delete process.env.TZ;
  else process.env.TZ = originalTZ;
});

beforeEach(() => {
  get.mockReset();
  post.mockReset();
  put.mockReset();
  navigate.mockReset();
  settings = { ...SETTINGS };
  // Only the clock is faked, so waitFor keeps working; winter makes Berlin UTC+1.
  vi.useFakeTimers({ toFake: ['Date'] });
  vi.setSystemTime(new Date('2026-01-15T12:00:00Z'));
  vi.stubGlobal(
    'fetch',
    vi.fn(() => {
      throw new Error('the page must call the SDK api client, not fetch');
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('DreamingPage', () => {
  it('saves settings without echoing the key', async () => {
    stub();
    renderPage();
    const key = (await screen.findByLabelText('API key')) as HTMLInputElement;
    expect(key.placeholder).toBe('•••• set');

    // Nothing typed: the PUT carries no apiKey, so the stored key is kept.
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0][1]).not.toHaveProperty('apiKey');

    fireEvent.change(key, { target: { value: 'sk-secret' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(2));
    expect(put.mock.calls[1][1]).toMatchObject({
      apiKey: 'sk-secret',
      provider: 'openai',
      model: 'gpt-x',
    });
    await waitFor(() =>
      expect((screen.getByLabelText('API key') as HTMLInputElement).value).toBe(
        '',
      ),
    );
    expect(document.body.textContent).not.toContain('sk-secret');
  });

  it('sends the output limit, and 0 when the box is empty', async () => {
    stub();
    renderPage();
    const limit = (await screen.findByLabelText(
      'Max output tokens',
    )) as HTMLInputElement;
    expect(limit.value).toBe('');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0][1]).toMatchObject({ maxOutputTokens: 0 });

    fireEvent.change(limit, { target: { value: '32768' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(2));
    expect(put.mock.calls[1][1]).toMatchObject({ maxOutputTokens: 32768 });
  });

  it('start time is converted to UTC', async () => {
    stub();
    renderPage();
    const time = (await screen.findByLabelText(
      'Start time',
    )) as HTMLInputElement;
    // Stored 01:00 UTC reads 02:00 on a Berlin wall clock in winter.
    expect(time.value).toBe('02:00');

    fireEvent.change(time, { target: { value: '03:00' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalled());
    expect(put.mock.calls[0][1]).toMatchObject({
      startTime: '02:00',
      frequency: 'daily',
    });
  });

  it('shows the weekday only for weekly', async () => {
    stub();
    renderPage();
    await screen.findByLabelText('Frequency');
    expect(screen.queryByLabelText('Weekday')).toBeNull();
    fireEvent.change(screen.getByLabelText('Frequency'), {
      target: { value: 'weekly' },
    });
    expect(screen.getByLabelText('Weekday')).toBeTruthy();
  });

  it('run now posts and shows the queue', async () => {
    stub();
    renderPage();
    expect(await screen.findByText('Round: 1/4')).toBeTruthy();
    fireEvent.click(screen.getAllByRole('button', { name: 'Run now' })[0]);
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/setup/dreaming/run', {}),
    );
  });

  it('shows the next round in local time between rounds and disables run now while off', async () => {
    settings = { ...SETTINGS, dreamingOn: false };
    stub();
    renderPage();
    await screen.findByLabelText('Start time');
    for (const button of screen.getAllByRole('button', { name: 'Run now' })) {
      expect((button as HTMLButtonElement).disabled).toBe(true);
    }
    expect(screen.queryByText(/Next round/)).toBeNull();

    cleanup();
    settings = { ...SETTINGS };
    get.mockImplementation((path: string) =>
      path === '/setup/dreaming/status'
        ? Promise.resolve({ ...STATUS, currentRound: null })
        : path === '/setup/settings'
          ? Promise.resolve(settings)
          : Promise.resolve(METRICS),
    );
    renderPage();
    expect(
      await screen.findByText('Next round: 2026-01-16 02:00'),
    ).toBeTruthy();
  });

  it('per-agent run now posts the agent id', async () => {
    stub();
    renderPage();
    const row = (await screen.findByText('Beta')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'Run now' }));
    await waitFor(() =>
      expect(post).toHaveBeenCalledWith('/setup/dreaming/run', {
        agentId: 'a-2',
      }),
    );
  });

  it('excludes an agent through the settings delta once confirmed', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => true),
    );
    stub();
    renderPage();
    const row = (await screen.findByText('Beta')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'Exclude' }));
    expect(window.confirm).toHaveBeenCalledWith(
      'Exclude Beta? Its memory tools are refused from now on and its dreamer is removed.',
    );
    await waitFor(() =>
      expect(put).toHaveBeenCalledWith('/setup/settings', {
        excludeAdd: ['a-2'],
      }),
    );
  });

  it('does not exclude when the confirm is declined', async () => {
    vi.stubGlobal(
      'confirm',
      vi.fn(() => false),
    );
    stub();
    renderPage();
    const row = (await screen.findByText('Beta')).closest('tr')!;
    fireEvent.click(within(row).getByRole('button', { name: 'Exclude' }));
    expect(window.confirm).toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
  });

  it('does not pre-fill a provider the settings do not name', async () => {
    settings = {
      ...SETTINGS,
      dreamingOn: false,
      provider: '',
      model: '',
      keySet: false,
    };
    stub();
    renderPage();
    const provider = (await screen.findByLabelText(
      'Provider',
    )) as HTMLSelectElement;
    expect(provider.value).toBe('');
    expect(provider.options[0].textContent).toBe('Choose…');
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(1));
    expect(put.mock.calls[0][1]).not.toHaveProperty('provider');

    fireEvent.change(provider, { target: { value: 'anthropic' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(put).toHaveBeenCalledTimes(2));
    expect(put.mock.calls[1][1]).toMatchObject({ provider: 'anthropic' });
  });

  it('offers no empty provider once one is stored', async () => {
    stub();
    renderPage();
    const provider = (await screen.findByLabelText(
      'Provider',
    )) as HTMLSelectElement;
    expect(provider.value).toBe('openai');
    expect(Array.from(provider.options).map((o) => o.value)).not.toContain('');
  });

  it('hides the event link when the run has no event', async () => {
    stub();
    const plain = {
      ...STATUS,
      agents: [
        {
          ...STATUS.agents[1],
          lastRun: { ...STATUS.agents[1].lastRun!, eventId: '' },
        },
      ],
    };
    get.mockImplementation((path: string) =>
      path === '/setup/dreaming/status'
        ? Promise.resolve(plain)
        : path === '/setup/settings'
          ? Promise.resolve(settings)
          : Promise.resolve({ ...METRICS, agents: [] }),
    );
    renderPage();
    const beta = (await screen.findByText('Beta')).closest('tr')!;
    await waitFor(() => expect(beta.textContent).toContain('2026-01-14 02:20'));
    expect(within(beta).queryByRole('link')).toBeNull();
  });

  it("shows the per-agent state, memories, the run's duration and its event link", async () => {
    stub();
    renderPage();
    const alpha = (await screen.findByText('Alpha')).closest('tr')!;
    expect(alpha.textContent).toContain('dreaming since 02:30');
    const beta = screen.getByText('Beta').closest('tr')!;
    expect(beta.textContent).toContain('queued #2');
    expect(beta.textContent).toContain('40 (−3)');
    expect(beta.textContent).toContain('6 / 2 / 1');
    expect(beta.textContent).toContain('25%');
    expect(beta.textContent).toContain('20m 5s');
    const link = within(beta).getByText('2026-01-14 02:20');
    expect(link.getAttribute('href')).toBe('/observability/events/evt-9');
    fireEvent.click(link);
    expect(navigate).toHaveBeenCalledWith('/observability/events/evt-9');
  });

  it('shows the missing-key banner', async () => {
    settings = {
      ...SETTINGS,
      dreamingKeyConfigured: false,
      keyUnreadable: false,
    };
    stub();
    renderPage();
    expect(
      await screen.findByText(
        "Dreaming needs the plugin's encryption key — see README › Dreaming key.",
      ),
    ).toBeTruthy();
    expect(
      screen.queryByText(
        "The stored key can't be read any more — enter it again.",
      ),
    ).toBeNull();
  });

  it('shows the unreadable-key and no-key banners', async () => {
    settings = { ...SETTINGS, keySet: true, keyUnreadable: true };
    stub();
    renderPage();
    expect(
      await screen.findByText(
        "The stored key can't be read any more — enter it again.",
      ),
    ).toBeTruthy();
    cleanup();
    settings = { ...SETTINGS, keySet: false };
    stub();
    renderPage();
    expect(
      await screen.findByText('Enter the key to cover new agents.'),
    ).toBeTruthy();
  });

  it('renders totals and a bar per night', async () => {
    stub();
    const { container } = renderPage();
    await screen.findByText('Runs: 7');
    for (const text of [
      'Merged: 11',
      'Sharpened: 5',
      'Forgotten: 2',
      'Timed out: 1',
    ]) {
      expect(screen.getByText(text)).toBeTruthy();
    }
    expect(container.querySelectorAll('svg g[data-day]').length).toBe(3);
    expect(container.querySelectorAll('svg rect').length).toBe(5);
    expect(get).toHaveBeenCalledWith('/setup/dreaming/metrics', {
      query: { days: '30' },
    });
  });

  it('names no dreamer agent or trigger', async () => {
    stub();
    renderPage();
    await screen.findByText('Runs: 7');
    expect(document.body.textContent).not.toMatch(/dreamer|trigger|cron/i);
  });

  it('subscribes to status changes and refreshes over HTTP while polling is suppressed', async () => {
    stub();
    const socket = new FakeSocket();
    const openWebSocket = vi.fn(() => socket as unknown as WebSocket);
    const intervals = vi.spyOn(globalThis, 'setInterval');
    const clears = vi.spyOn(globalThis, 'clearInterval');
    renderPageWithSocket(openWebSocket);
    await screen.findByText('Round: 1/4');

    expect(openWebSocket).toHaveBeenCalledWith('/setup/dreaming/status/ws');
    expect(statusCallCount()).toBe(1);
    act(() => socket.emit('open'));
    await waitFor(() => expect(statusCallCount()).toBe(2));
    expect(clears).toHaveBeenCalled();

    act(() => socket.emit('message'));
    await waitFor(() => expect(statusCallCount()).toBe(3));
    // Opening the socket cleared the one polling timer; a message does not
    // create another one.
    expect(
      intervals.mock.calls.filter(([, delay]) => delay === 15_000),
    ).toHaveLength(1);
  });

  it('uses the 15-second polling fallback when the SDK has no WebSocket method', async () => {
    stub();
    const intervals = vi.spyOn(globalThis, 'setInterval');
    renderPage();
    await screen.findByText('Round: 1/4');
    const poll = intervals.mock.calls.find(
      ([, delay]) => delay === 15_000,
    )?.[0];
    expect(poll).toBeTypeOf('function');

    act(() => (poll as () => void)());
    await waitFor(() => expect(statusCallCount()).toBe(2));
  });

  it('falls back to polling when opening the socket throws', async () => {
    stub();
    const intervals = vi.spyOn(globalThis, 'setInterval');
    renderPageWithSocket(() => {
      throw new Error('subscriptions unavailable');
    });
    await screen.findByText('Round: 1/4');
    const poll = intervals.mock.calls.find(
      ([, delay]) => delay === 15_000,
    )?.[0];
    expect(poll).toBeTypeOf('function');

    act(() => (poll as () => void)());
    await waitFor(() => expect(statusCallCount()).toBe(2));
  });

  it.each(['error', 'close'])(
    'restarts polling when an open socket emits %s',
    async (event) => {
      stub();
      const socket = new FakeSocket();
      const intervals = vi.spyOn(globalThis, 'setInterval');
      renderPageWithSocket(() => socket as unknown as WebSocket);
      await screen.findByText('Round: 1/4');
      act(() => socket.emit('open'));
      await waitFor(() => expect(statusCallCount()).toBe(2));

      act(() => socket.emit(event));
      const polls = intervals.mock.calls.filter(
        ([, delay]) => delay === 15_000,
      );
      expect(polls).toHaveLength(2);
      act(() => (polls[1][0] as () => void)());
      await waitFor(() => expect(statusCallCount()).toBe(3));
    },
  );

  it('does not let an older HTTP response overwrite the socket-open refresh', async () => {
    const pending: Array<(value: DreamingStatus) => void> = [];
    get.mockImplementation((path: string) => {
      if (path === '/setup/settings') return Promise.resolve(settings);
      if (path === '/setup/dreaming/status') {
        return new Promise<DreamingStatus>((resolve) => pending.push(resolve));
      }
      if (path === '/setup/dreaming/metrics') return Promise.resolve(METRICS);
      return Promise.reject(new Error(`unexpected api.get("${path}")`));
    });
    const socket = new FakeSocket();
    renderPageWithSocket(() => socket as unknown as WebSocket);
    expect(pending).toHaveLength(1);

    act(() => socket.emit('open'));
    expect(pending).toHaveLength(2);
    const latest = {
      ...STATUS,
      currentRound: { ...STATUS.currentRound!, done: 4 },
    };
    await act(async () => {
      pending[1](latest);
      await Promise.resolve();
    });
    expect(screen.getByText('Round: 4/4')).toBeTruthy();

    await act(async () => {
      pending[0](STATUS);
      await Promise.resolve();
    });
    expect(screen.getByText('Round: 4/4')).toBeTruthy();
    expect(screen.queryByText('Round: 1/4')).toBeNull();
  });
});
