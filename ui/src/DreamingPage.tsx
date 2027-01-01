import {
  Button,
  Input,
  Notice,
  Panel,
  RegisterTable,
  Select,
  Tag,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useEffect, useRef, useState } from 'react';
import {
  failureMessage,
  getDreamingMetrics,
  getDreamingStatus,
  getSettings,
  putSettings,
  runDreaming,
} from './api';
import type {
  DreamingAgentMetrics,
  DreamingAgentStatus,
  DreamingFrequency,
  DreamingMetrics,
  DreamingNight,
  DreamingStatus,
  LastRun,
  MemoryApi,
  MemorySettings,
  SettingsPatch,
} from './api';

// DreamingPage fills the manifest's page "/dreaming" (admin only, like every route it
// calls). Dreaming is one setting here: a switch, the provider the dreamers run on, and
// when a round starts. Which agents dream, the dreamer agents and their triggers, and
// the queue that runs one dream at a time are the plugin's business and are never named
// on this page; the README's Dreaming section describes them.
//
// Every read stands alone and every failure is a Notice, never a throw, so one route
// that will not answer does not take the rest of the page with it.

// The providers the dreamer can run on, with the ids the backend takes.
export const PROVIDERS = [
  { value: 'ollama-cloud', label: 'Ollama Cloud' },
  { value: 'opencode', label: 'OpenCode' },
  { value: 'alibaba-cloud', label: 'Alibaba Cloud' },
  { value: 'openai', label: 'OpenAI' },
  { value: 'anthropic', label: 'Anthropic' },
  { value: 'google', label: 'Google' },
  { value: 'custom', label: 'Custom (OpenAI-compatible URL)' },
];

const FREQUENCIES: { value: DreamingFrequency; label: string }[] = [
  { value: 'daily', label: 'Daily' },
  { value: 'every-2-days', label: 'Every 2 days' },
  { value: 'weekly', label: 'Weekly' },
];

const WEEKDAYS = [
  'Sunday',
  'Monday',
  'Tuesday',
  'Wednesday',
  'Thursday',
  'Friday',
  'Saturday',
].map((label, index) => ({ value: String(index), label }));

// Fallback polling while the page is open without a healthy status socket.
const STATUS_POLL_MS = 15_000;

// -- time: the backend speaks UTC, the operator reads the clock on the wall ----------------

const pad = (n: number) => String(n).padStart(2, '0');

function parseClock(time: string): [number, number] {
  const [h, m] = time.split(':').map(Number);
  return [Number.isFinite(h) ? h : 0, Number.isFinite(m) ? m : 0];
}

// utcToLocal shows a UTC start time and weekday on the viewer's clock. The offset is the
// one in force today, so a start time saved across a DST change shifts by an hour for the
// weeks the offset differs; the stored UTC value is what actually runs.
export function utcToLocal(
  time: string,
  weekday: number,
): { time: string; weekday: number } {
  const [h, m] = parseClock(time);
  const now = new Date();
  const d = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate(), h, m),
  );
  d.setUTCDate(d.getUTCDate() + ((weekday - d.getUTCDay() + 7) % 7));
  return {
    time: `${pad(d.getHours())}:${pad(d.getMinutes())}`,
    weekday: d.getDay(),
  };
}

// localToUtc is the inverse, for what the viewer typed.
export function localToUtc(
  time: string,
  weekday: number,
): { time: string; weekday: number } {
  const [h, m] = parseClock(time);
  const now = new Date();
  const d = new Date(now.getFullYear(), now.getMonth(), now.getDate(), h, m);
  d.setDate(d.getDate() + ((weekday - d.getDay() + 7) % 7));
  return {
    time: `${pad(d.getUTCHours())}:${pad(d.getUTCMinutes())}`,
    weekday: d.getUTCDay(),
  };
}

function localInstant(value: string | null): string {
  if (value === null) return '—';
  const d = new Date(value);
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() < 2) return '—';
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

// duration reads a run's length the way a person says it: 42s, 20m 5s, 1h 3m.
export function duration(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${s % 60}s`;
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
}

function localClock(value: string | null): string {
  const d = value === null ? new Date(NaN) : new Date(value);
  return Number.isNaN(d.getTime())
    ? '—'
    : `${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

// -- the settings form -----------------------------------------------------------------------

// Draft is the form as the operator sees it: the time and weekday in local terms, the key
// only while typed. It is rebuilt from the stored settings after every load and save. The
// provider is "" while the settings name none: it is never guessed, because a provider
// saved while existing dreamers are being adopted would race that adoption.
interface Draft {
  on: boolean;
  provider: string;
  model: string;
  customUrl: string;
  maxOutputTokens: string;
  apiKey: string;
  frequency: DreamingFrequency;
  time: string;
  weekday: number;
}

function draftOf(settings: MemorySettings): Draft {
  const local = utcToLocal(
    settings.startTime ?? '02:00',
    settings.startWeekday ?? 0,
  );
  return {
    on: settings.dreamingOn ?? false,
    provider: settings.provider ?? '',
    model: settings.model ?? '',
    customUrl: settings.customUrl ?? '',
    maxOutputTokens: settings.maxOutputTokens
      ? String(settings.maxOutputTokens)
      : '',
    apiKey: '',
    frequency: settings.frequency ?? 'daily',
    time: local.time,
    weekday: local.weekday,
  };
}

export function DreamingPage() {
  const { api: contextApi, navigate } = usePluginContext();
  // openWebSocket is optional in the console SDK; the page keeps its HTTP
  // polling fallback for consoles that predate subscriptions.
  const api = contextApi as MemoryApi;

  const [settings, setSettings] = useState<MemorySettings | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [status, setStatus] = useState<DreamingStatus | null>(null);
  const [metrics, setMetrics] = useState<DreamingMetrics | null>(null);
  const [errors, setErrors] = useState<{
    settings?: string;
    status?: string;
    metrics?: string;
    action?: string;
  }>({});
  const [busy, setBusy] = useState(false);
  const statusGeneration = useRef(0);

  const fail = (key: keyof typeof errors, message: string | null) =>
    setErrors((current) => ({ ...current, [key]: message ?? undefined }));

  const adopt = (next: MemorySettings) => {
    setSettings(next);
    setDraft(draftOf(next));
  };

  const loadStatus = (isCurrent: () => boolean = () => true) => {
    // Every status read supersedes the previous one, including reads started by
    // Save/Run now. A slower response can therefore never overwrite a newer one.
    const generation = ++statusGeneration.current;
    return getDreamingStatus(api).then(
      (next) => {
        if (!isCurrent() || generation !== statusGeneration.current) return;
        setStatus(next);
        fail('status', null);
      },
      (error: unknown) => {
        if (isCurrent() && generation === statusGeneration.current) {
          fail(
            'status',
            failureMessage(error, 'Could not load the dreaming queue'),
          );
        }
      },
    );
  };

  const loadMetrics = (isCurrent: () => boolean = () => true) =>
    getDreamingMetrics(api, 30).then(
      (next) => {
        if (!isCurrent()) return;
        setMetrics(next);
        fail('metrics', null);
      },
      (error: unknown) => {
        if (isCurrent()) {
          fail(
            'metrics',
            failureMessage(error, 'Could not load the dreaming metrics'),
          );
        }
      },
    );

  const loadAll = () => {
    void loadStatus();
    void loadMetrics();
  };

  useEffect(() => {
    let cancelled = false;
    let socket: WebSocket | undefined;
    let socketOpen = false;
    let pollTimer: ReturnType<typeof setInterval> | undefined;

    // A notification is only an invalidation: read the status over HTTP. The
    // generation in loadStatus prevents an older HTTP response from overwriting
    // a newer one when the socket opens while the initial request is in flight.
    const refreshStatus = () => {
      if (!cancelled) void loadStatus(() => !cancelled);
    };
    const refreshMetrics = () => {
      if (!cancelled) void loadMetrics(() => !cancelled);
    };
    const stopPolling = () => {
      if (pollTimer !== undefined) {
        clearInterval(pollTimer);
        pollTimer = undefined;
      }
    };
    const startPolling = () => {
      if (cancelled || pollTimer !== undefined) return;
      pollTimer = setInterval(() => {
        if (!cancelled) refreshStatus();
      }, STATUS_POLL_MS);
    };
    const fallbackToPolling = () => {
      if (cancelled) return;
      socketOpen = false;
      startPolling();
    };

    getSettings(api).then(
      (next) => {
        if (!cancelled) {
          adopt(next);
          fail('settings', null);
        }
      },
      (error: unknown) => {
        if (!cancelled)
          fail(
            'settings',
            failureMessage(error, 'Could not load the dreaming settings'),
          );
      },
    );
    refreshStatus();
    refreshMetrics();
    // Poll while the socket is connecting and whenever subscription is absent,
    // fails, or closes. Opening a healthy socket suppresses the interval.
    startPolling();

    if (typeof api.openWebSocket === 'function') {
      try {
        const currentSocket = api.openWebSocket('/setup/dreaming/status/ws');
        socket = currentSocket || undefined;
        if (!currentSocket) {
          fallbackToPolling();
        } else {
          const isCurrentSocket = () => !cancelled && socket === currentSocket;
          const onOpen = () => {
            if (!isCurrentSocket() || socketOpen) return;
            socketOpen = true;
            stopPolling();
            // Close the subscription/initial-load race with one HTTP read.
            refreshStatus();
          };
          currentSocket.addEventListener('open', onOpen);
          currentSocket.addEventListener('message', () => {
            if (!isCurrentSocket() || !socketOpen) return;
            refreshStatus();
          });
          currentSocket.addEventListener('error', () => {
            if (isCurrentSocket()) fallbackToPolling();
          });
          currentSocket.addEventListener('close', () => {
            if (isCurrentSocket()) fallbackToPolling();
          });
          // A test or an SDK wrapper may return an already-open socket.
          if (currentSocket.readyState === 1) onOpen();
        }
      } catch {
        fallbackToPolling();
      }
    }

    return () => {
      cancelled = true;
      statusGeneration.current += 1;
      stopPolling();
      if (socket !== undefined) {
        try {
          socket.close();
        } catch {
          // Cleanup is best-effort; the page is already unmounting.
        }
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [api]);

  const set = (patch: Partial<Draft>) =>
    setDraft((current) =>
      current === null ? current : { ...current, ...patch },
    );

  const save = async () => {
    if (draft === null) return;
    setBusy(true);
    fail('action', null);
    const utc = localToUtc(draft.time, draft.weekday);
    const patch: SettingsPatch = {
      dreamingOn: draft.on,
      model: draft.model.trim(),
      customUrl: draft.provider === 'custom' ? draft.customUrl.trim() : '',
      maxOutputTokens: Number(draft.maxOutputTokens),
      frequency: draft.frequency,
      startTime: utc.time,
      startWeekday: utc.weekday,
    };
    // No provider chosen yet is no provider sent, so nothing is set by default.
    if (draft.provider !== '') patch.provider = draft.provider;
    // The key is write-only: sent when typed, left alone (kept) when the box is empty.
    if (draft.apiKey !== '') patch.apiKey = draft.apiKey;
    try {
      adopt(await putSettings(api, patch));
    } catch (error: unknown) {
      fail(
        'action',
        failureMessage(error, 'Saving the dreaming settings failed'),
      );
    } finally {
      // Whatever the answer, the typed key goes: it must not outlive the request.
      setDraft((current) =>
        current === null ? current : { ...current, apiKey: '' },
      );
      setBusy(false);
      loadAll();
    }
  };

  const run = async (agentId?: string) => {
    setBusy(true);
    fail('action', null);
    try {
      await runDreaming(api, agentId);
    } catch (error: unknown) {
      fail('action', failureMessage(error, 'Could not start dreaming'));
    } finally {
      setBusy(false);
      loadAll();
    }
  };

  const exclude = async (agentId: string, name: string) => {
    if (
      !window.confirm(
        `Exclude ${name}? Its memory tools are refused from now on and its dreamer is removed.`,
      )
    ) {
      return;
    }
    setBusy(true);
    fail('action', null);
    try {
      await putSettings(api, { excludeAdd: [agentId] });
      const next = await getSettings(api);
      setSettings(next);
    } catch (error: unknown) {
      fail('action', failureMessage(error, 'Excluding failed'));
    } finally {
      setBusy(false);
    }
  };

  const dreamingOn = settings?.dreamingOn ?? false;
  const excludedIds = (settings?.excluded ?? []).map((entry) => entry.agentId);
  const rows = agentRows(status, metrics);
  const round = status?.currentRound ?? null;
  const missingCustomUrl =
    draft !== null &&
    draft.on &&
    draft.provider === 'custom' &&
    draft.customUrl.trim() === '';

  return (
    <div className="memory-dreaming-page stack gap-lg">
      {errors.settings !== undefined && (
        <Notice variant="err">{errors.settings}</Notice>
      )}
      {errors.action !== undefined && (
        <Notice variant="err">{errors.action}</Notice>
      )}

      {settings !== null && settings.dreamingKeyConfigured === false && (
        <Notice variant="warn">
          Dreaming needs the plugin's encryption key — see README › Dreaming
          key.
        </Notice>
      )}
      {settings !== null && settings.keyUnreadable === true && (
        <Notice variant="warn">
          The stored key can't be read any more — enter it again.
        </Notice>
      )}
      {settings !== null && settings.keySet !== true && dreamingOn && (
        <Notice variant="warn">Enter the key to cover new agents.</Notice>
      )}

      {draft !== null && settings !== null && (
        <Panel title="Settings" className="memory-dreaming-settings">
          <div className="memory-dreaming-form cluster">
            <label>
              <input
                type="checkbox"
                role="switch"
                checked={draft.on}
                disabled={busy}
                onChange={() => set({ on: !draft.on })}
              />{' '}
              Dreaming
            </label>
            <Select
              aria-label="Provider"
              value={draft.provider}
              onChange={(provider: string) => set({ provider })}
              options={PROVIDERS}
              emptyLabel={settings.provider ? undefined : 'Choose…'}
              disabled={busy}
            />
            <Input
              aria-label="Model"
              placeholder="a strong model, not a flash one"
              value={draft.model}
              onChange={(e: { target: { value: string } }) =>
                set({ model: e.target.value })
              }
              disabled={busy}
            />
            {draft.provider === 'custom' && (
              <Input
                aria-label="URL"
                placeholder="https://…/v1 (required)"
                value={draft.customUrl}
                onChange={(e: { target: { value: string } }) =>
                  set({ customUrl: e.target.value })
                }
                disabled={busy}
              />
            )}
            <input
              type="number"
              min={1024}
              aria-label="Max output tokens"
              placeholder="max output tokens (default)"
              value={draft.maxOutputTokens}
              onChange={(e) => set({ maxOutputTokens: e.target.value })}
              disabled={busy}
            />
            <input
              type="password"
              autoComplete="off"
              aria-label="API key"
              placeholder={settings.keySet ? '•••• set' : 'API key'}
              value={draft.apiKey}
              onChange={(e) => set({ apiKey: e.target.value })}
              disabled={busy}
            />
            <Select
              aria-label="Frequency"
              value={draft.frequency}
              onChange={(frequency: string) =>
                set({ frequency: frequency as DreamingFrequency })
              }
              options={FREQUENCIES}
              disabled={busy}
            />
            <input
              type="time"
              aria-label="Start time"
              value={draft.time}
              onChange={(e) => set({ time: e.target.value })}
              disabled={busy}
            />
            {draft.frequency === 'weekly' && (
              <Select
                aria-label="Weekday"
                value={String(draft.weekday)}
                onChange={(day: string) => set({ weekday: Number(day) })}
                options={WEEKDAYS}
                disabled={busy}
              />
            )}
          </div>
          <p className="memory-setup-status text-muted">
            Start time is shown in your local time. A round dreams one agent at
            a time, so the last one may start well after the start time. Max
            output tokens caps one model reply, thinking included; raise it if
            dreams are cut off.
          </p>
          <div className="memory-setup-controls cluster">
            <Button
              variant="primary"
              disabled={busy || draft.time === '' || missingCustomUrl}
              onClick={save}
            >
              Save
            </Button>
          </div>
        </Panel>
      )}

      {errors.status !== undefined && (
        <Notice variant="err">{errors.status}</Notice>
      )}
      <div className="memory-setup-controls cluster">
        <Button
          variant="primary"
          disabled={busy || !dreamingOn}
          onClick={() => run()}
        >
          Run now
        </Button>
        {round !== null ? (
          <span className="memory-setup-status text-muted text-sm">
            Round: {round.done}/{round.total}
          </span>
        ) : (
          dreamingOn &&
          status?.nextRoundAt != null && (
            <span className="memory-setup-status text-muted text-sm">
              Next round: {localInstant(status.nextRoundAt)}
            </span>
          )
        )}
      </div>

      {errors.metrics !== undefined && (
        <Notice variant="err">{errors.metrics}</Notice>
      )}
      {metrics !== null && (
        <Panel
          title={`Last ${metrics.days} nights`}
          className="memory-dreaming-metrics"
        >
          <ul
            className="memory-dreaming-totals cluster gap-lg"
            style={{ listStyle: 'none', margin: 0, padding: 0 }}
          >
            <li>Runs: {metrics.totals.runs}</li>
            <li>Merged: {metrics.totals.merged}</li>
            <li>Sharpened: {metrics.totals.sharpened}</li>
            <li>Forgotten: {metrics.totals.forgotten}</li>
            <li>Timed out: {metrics.totals.timedOut}</li>
          </ul>
          <NightChart nights={metrics.nights} />
        </Panel>
      )}

      <Panel title="Agents" className="memory-dreaming-agents">
        <RegisterTable
          rows={rows}
          columns={agentColumns({
            busy,
            dreamingOn,
            excludedIds: settings === null ? null : excludedIds,
            run: (id) => void run(id),
            exclude: (id, name) => void exclude(id, name),
            open: (eventId) =>
              navigate(`/observability/events/${encodeURIComponent(eventId)}`),
          })}
          rowKey={(row: AgentRow) => row.agentId}
          emptyLabel={
            status === null && metrics === null
              ? 'Loading…'
              : 'No agents dream yet.'
          }
        />
      </Panel>
    </div>
  );
}

// -- the chart -----------------------------------------------------------------------------------

// The three series, coloured with the console's own theme variables so dark mode moves them.
const SERIES = [
  { key: 'merged', label: 'Merged', color: 'var(--ok)' },
  { key: 'sharpened', label: 'Sharpened', color: 'var(--signal)' },
  { key: 'forgotten', label: 'Forgotten', color: 'var(--err)' },
] as const;

const CHART_W = 600;
const CHART_H = 120;

// NightChart is a stacked bar per night in plain SVG: no chart library, so the bundle
// carries nothing the console does not already provide.
function NightChart({ nights }: { nights: DreamingNight[] }) {
  const peak = Math.max(
    1,
    ...nights.map((n) => n.merged + n.sharpened + n.forgotten),
  );
  const slot = CHART_W / Math.max(1, nights.length);
  return (
    <div className="memory-dreaming-chart">
      <svg
        viewBox={`0 0 ${CHART_W} ${CHART_H}`}
        width="100%"
        height={CHART_H}
        role="img"
        aria-label="Memories merged, sharpened and forgotten per night"
      >
        {nights.map((night, index) => {
          let y = CHART_H;
          return (
            <g key={night.day} data-day={night.day}>
              <title>
                {`${night.day}: ${night.merged} merged, ${night.sharpened} sharpened, ${night.forgotten} forgotten`}
              </title>
              {SERIES.map((series) => {
                const height = (night[series.key] / peak) * CHART_H;
                y -= height;
                return height === 0 ? null : (
                  <rect
                    key={series.key}
                    x={index * slot + slot * 0.1}
                    y={y}
                    width={slot * 0.8}
                    height={height}
                    fill={series.color}
                    data-series={series.key}
                  />
                );
              })}
            </g>
          );
        })}
      </svg>
      <p className="memory-dreaming-legend cluster text-sm text-muted">
        {SERIES.map((series) => (
          <span key={series.key}>
            <span
              aria-hidden="true"
              style={{
                display: 'inline-block',
                width: 10,
                height: 10,
                background: series.color,
                marginRight: 4,
              }}
            />
            {series.label}{' '}
          </span>
        ))}
      </p>
    </div>
  );
}

// -- the per-agent table ---------------------------------------------------------------------------

// AgentRow joins the live queue with the window's metrics on the agent id; either side
// may be missing while the other has loaded.
interface AgentRow {
  agentId: string;
  name: string;
  queue: DreamingAgentStatus | null;
  metrics: DreamingAgentMetrics | null;
}

function agentRows(
  status: DreamingStatus | null,
  metrics: DreamingMetrics | null,
): AgentRow[] {
  const rows = new Map<string, AgentRow>();
  for (const q of status?.agents ?? []) {
    rows.set(q.agentId, {
      agentId: q.agentId,
      name: q.name,
      queue: q,
      metrics: null,
    });
  }
  for (const m of metrics?.agents ?? []) {
    const row = rows.get(m.agentId);
    if (row) row.metrics = m;
    else
      rows.set(m.agentId, {
        agentId: m.agentId,
        name: m.name,
        queue: null,
        metrics: m,
      });
  }
  return Array.from(rows.values());
}

function lastRunOf(row: AgentRow): LastRun | null {
  return row.queue?.lastRun ?? row.metrics?.lastRun ?? null;
}

function stateText(row: AgentRow): string {
  const queue = row.queue;
  switch (queue?.state) {
    case 'queued':
      return `queued #${queue.position}`;
    case 'starting':
      return 'starting…';
    case 'dreaming':
      return `dreaming since ${localClock(queue.since)}`;
  }
  return lastRunOf(row)?.outcome ?? '—';
}

function agentColumns(props: {
  busy: boolean;
  dreamingOn: boolean;
  excludedIds: string[] | null;
  run: (agentId: string) => void;
  exclude: (agentId: string, name: string) => void;
  open: (eventId: string) => void;
}) {
  return [
    { key: 'agent', header: 'Agent', cell: (row: AgentRow) => row.name },
    { key: 'state', header: 'State', cell: (row: AgentRow) => stateText(row) },
    {
      key: 'last',
      header: 'Last run',
      cell: (row: AgentRow) => {
        const last = lastRunOf(row);
        if (last === null) return '—';
        const when = localInstant(last.endedAt ?? last.startedAt);
        const took =
          last.durationSeconds == null
            ? null
            : ` (${duration(last.durationSeconds)})`;
        // The console's event page is keyed by the event, not the invocation; a run the
        // hub named no event for gets no link.
        if (!last.eventId) return `${when}${took ?? ''}`;
        const to = `/observability/events/${encodeURIComponent(last.eventId)}`;
        return (
          <>
            <a
              className="text-link"
              href={to}
              onClick={(event) => {
                event.preventDefault();
                props.open(last.eventId);
              }}
            >
              {when}
            </a>
            {took}
          </>
        );
      },
    },
    {
      key: 'memories',
      header: 'Memories',
      cell: (row: AgentRow) => {
        if (row.metrics === null) return '—';
        const delta = row.metrics.memoryDelta;
        return `${row.metrics.memoriesNow} (${delta > 0 ? '+' : delta < 0 ? '−' : '±'}${Math.abs(delta)})`;
      },
    },
    {
      key: 'changes',
      header: 'Merged / Sharpened / Forgotten',
      cell: (row: AgentRow) =>
        row.metrics === null
          ? '—'
          : `${row.metrics.merged} / ${row.metrics.sharpened} / ${row.metrics.forgotten}`,
    },
    {
      key: 'recalled',
      header: 'Recalled %',
      cell: (row: AgentRow) =>
        row.metrics === null
          ? '—'
          : `${Math.round(row.metrics.recalledShare * 100)}%`,
    },
    {
      key: 'actions',
      header: '',
      cell: (row: AgentRow) => (
        <span className="memory-setup-row-actions cluster gap-sm">
          <Button
            size="sm"
            disabled={props.busy || !props.dreamingOn}
            onClick={() => props.run(row.agentId)}
          >
            Run now
          </Button>{' '}
          {props.excludedIds !== null &&
            (props.excludedIds.includes(row.agentId) ? (
              <Tag>excluded</Tag>
            ) : (
              <Button
                size="sm"
                disabled={props.busy}
                onClick={() => props.exclude(row.agentId, row.name)}
              >
                Exclude
              </Button>
            ))}
        </span>
      ),
    },
  ];
}
