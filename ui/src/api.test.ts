// The one promise api.ts makes: every route is asked for as the plugin's own
// path — `/summaries`, never `/api/v1/plugins/memory/api/summaries`. The client
// the console hands `usePluginContext().api` is already bound to that prefix (and
// builds it off the console's own base URL, so a console under a sub-path works);
// a call that carries the prefix itself would be doubled and land on nothing.
//
// The file also holds the two readings every view makes of what a call left
// behind — a rejected call and an RFC3339 — because the same failure must not be
// worded one way in the page and another way in a slot.
import { describe, expect, it, vi } from 'vitest';
import {
  applySetup,
  failureMessage,
  formatInstant,
  getInvocationActivity,
  getMemories,
  getEligibility,
  getPersonaSummary,
  getSettings,
  getDreamingMetrics,
  getDreamingStatus,
  getSetupOptions,
  runDreaming,
  getSummaries,
  planSetup,
  putSettings,
  removeSetup,
  repairSetup,
} from './api';

// The fake client is the shape the SDK's HttpClient has for the parts this plugin
// uses: `get(path, { query })` and `post(path, body)` answering with JSON. Each call
// resolves to the empty body its route's Go handler writes on a nothing-to-show
// answer, so a typed caller has something shaped to flow through.
function fakeApi() {
  return {
    get: vi.fn(
      async (path: string, _init?: { query?: Record<string, string> }) => {
        if (path === '/setup/options')
          return { agents: [], pluginGroups: [], installs: [] };
        if (path === '/memories') return { agent: 'a-1', memories: [] };
        if (path === '/summaries') return { since: null, agents: [] };
        if (path.endsWith('/activity'))
          return { source: 'plugin', entries: [] };
        return { persona: 'p-1', agents: [] };
      },
    ),
    post: vi.fn(async (path: string, _body?: unknown) => {
      if (path === '/setup/plan' || path === '/setup/apply')
        return { ops: [], verdict: { blocking: [], warnings: [] } };
      if (path.endsWith('/repair')) return { ops: [], outcomes: [] };
      return { removed: true, reverted: [] };
    }),
    put: vi.fn(async (_path: string, _body?: unknown) => ({
      memoryAll: true,
      excluded: [],
    })),
    delete: vi.fn(async (_path: string) => ({ disabled: true })),
  };
}

describe('memory api', () => {
  it('asks for every route as a relative path', async () => {
    const api = fakeApi();

    await getMemories(api, { agent: 'a-1', q: 'deploy', limit: 20 });
    await getSummaries(api, { since: '7d' });
    await getInvocationActivity(api, 'inv-1');
    await getPersonaSummary(api, 'p-1', { since: '7d' });
    await getSetupOptions(api);
    await planSetup(api, ['a-1']);
    await applySetup(api, ['a-1']);
    await repairSetup(api, 'a-1');
    await removeSetup(api, 'a-1');

    const paths = api.get.mock.calls.map((call) => call[0]);
    expect(paths).toEqual([
      '/memories',
      '/summaries',
      '/invocations/inv-1/activity',
      '/personas/p-1/summary',
      '/setup/options',
    ]);
    // The wizard's writes are relative too, and the pick travels as `agentIds` —
    // the body the Go handlers decode.
    const posts = api.post.mock.calls.map((call) => call[0]);
    expect(posts).toEqual([
      '/setup/plan',
      '/setup/apply',
      '/setup/installs/a-1/repair',
      '/setup/installs/a-1/remove',
    ]);
    expect(api.post.mock.calls[0][1]).toEqual({ agentIds: ['a-1'] });
    // No call smuggles the mount prefix or a bare /api: the client owns both.
    for (const path of [...paths, ...posts]) {
      expect(path).not.toContain('/api/v1/');
      expect(path).not.toMatch(/^\/api\//);
    }
  });

  it('passes the query parameters the routes read', async () => {
    const api = fakeApi();

    await getMemories(api, { agent: 'a-1', q: 'deploy', limit: 5 });
    await getMemories(api, { agent: 'a-1' });
    await getSummaries(api, {});

    expect(api.get.mock.calls[0][1]).toEqual({
      query: { agent: 'a-1', q: 'deploy', limit: '5' },
    });
    // An unset parameter is absent, not empty: an empty `q` would be asked as a
    // search for the empty string, and an empty `since` reads differently per route.
    expect(api.get.mock.calls[1][1]).toEqual({ query: { agent: 'a-1' } });
    expect(api.get.mock.calls[2][1]).toEqual({ query: {} });
  });

  it('escapes ids into their paths', async () => {
    const api = fakeApi();

    await getInvocationActivity(api, 'inv/../../elsewhere');

    expect(api.get.mock.calls[0][0]).toBe(
      '/invocations/inv%2F..%2F..%2Felsewhere/activity',
    );
  });

  it("shows the phrase the backend answered with, and the view's words when there is none", () => {
    // The console's client rejects with an ApiError carrying `status` and the body's
    // `error` field as `message`; the plugin cannot import that class, so both are read
    // structurally. The backend's phrase is the one this plugin's routes wrote, so it is
    // the same words in every view — and it is the only thing that can tell "mem0 did not
    // answer" from "the hub did not answer", which both arrive as a 502.
    const mem0Down = Object.assign(new Error('mem0 unreachable'), {
      status: 502,
    });
    expect(failureMessage(mem0Down, 'Could not load the memories')).toBe(
      'mem0 unreachable',
    );

    const hubDown = Object.assign(new Error('hub unavailable'), {
      status: 502,
    });
    expect(
      failureMessage(hubDown, "Could not load this run's memory calls"),
    ).toBe('hub unavailable');

    // A refusal is the caller's own news, and it arrives in the backend's words too.
    const refused = Object.assign(new Error('forbidden'), { status: 403 });
    expect(failureMessage(refused, 'Could not load the memories')).toBe(
      'forbidden',
    );

    // A 502 that brought no phrase of its own is still the store not replying.
    const silentGateway = Object.assign(new Error(''), { status: 502 });
    expect(failureMessage(silentGateway, 'Could not load the memories')).toBe(
      'mem0 unreachable',
    );

    // And another status with nothing to say is named by the view, not blamed on mem0.
    const unavailable = Object.assign(new Error(''), { status: 503 });
    expect(failureMessage(unavailable, 'Could not load the memories')).toBe(
      'Could not load the memories',
    );
    // A rejection that is not an ApiError at all — a network error, a cancelled request —
    // has no status to read, and its own text ("Failed to fetch") is not a phrase about
    // this plugin's stores: the view's words, never the rejection's.
    expect(
      failureMessage(
        new Error('Failed to fetch'),
        'Could not load the memories',
      ),
    ).toBe('Could not load the memories');
    expect(failureMessage(undefined, 'Could not load the memories')).toBe(
      'Could not load the memories',
    );
  });

  it('reads an RFC3339 as a date and a time, and a null as an em dash', () => {
    // Deterministic and locale-free: the cell says the same thing in every
    // console, and a test can assert on the exact string.
    expect(formatInstant('2026-10-20T08:30:00Z')).toBe('2026-10-20 08:30');
    // Fractional seconds are dropped with them: only the minute is shown.
    expect(formatInstant('2026-10-20T09:14:05.771003Z')).toBe(
      '2026-10-20 09:14',
    );
    // An undated memory is not a zero time and not a blank cell.
    expect(formatInstant(null)).toBe('—');
    // And neither is the same absence arriving as Go's zero time: a date field that was a
    // time.Time rather than a pointer on the way out says "no date" as year 1, and a cell
    // reading "0001-01-01 00:00" looks like a date instead of a gap.
    expect(formatInstant('0001-01-01T00:00:00Z')).toBe('—');
    // Written with an offset rather than Z, it is still the same instant and still nothing.
    expect(formatInstant('0001-01-01T01:00:00+01:00')).toBe('—');
  });

  it('asks for the dreaming routes as relative paths with the bodies the handlers read', async () => {
    const api = fakeApi();

    await runDreaming(api);
    await runDreaming(api, 'a-1');
    await getDreamingStatus(api);
    await getDreamingMetrics(api);
    await getDreamingMetrics(api, 7);

    expect(api.post.mock.calls).toEqual([
      ['/setup/dreaming/run', {}],
      ['/setup/dreaming/run', { agentId: 'a-1' }],
    ]);
    expect(api.get.mock.calls).toEqual([
      ['/setup/dreaming/status'],
      ['/setup/dreaming/metrics', { query: { days: '30' } }],
      ['/setup/dreaming/metrics', { query: { days: '7' } }],
    ]);
  });

  it('asks for the settings and eligibility routes, and puts the patch as JSON', async () => {
    const api = fakeApi();

    await getSettings(api);
    await getEligibility(api);
    await putSettings(api, { memoryAll: true });
    await putSettings(api, { excluded: ['a-1'] });
    await putSettings(api, { excludeAdd: ['a-2'] });
    await putSettings(api, { excludeRemove: ['a-1'] });

    expect(api.get.mock.calls.map((c) => c[0])).toEqual([
      '/setup/settings',
      '/setup/eligibility',
    ]);
    expect(api.put.mock.calls).toEqual([
      ['/setup/settings', { memoryAll: true }],
      ['/setup/settings', { excluded: ['a-1'] }],
      ['/setup/settings', { excludeAdd: ['a-2'] }],
      ['/setup/settings', { excludeRemove: ['a-1'] }],
    ]);
  });
});
