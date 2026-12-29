import {
  Dot,
  Notice,
  Panel,
  RegisterTable,
  Tag,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useEffect, useState } from 'react';
import {
  failureMessage,
  formatInstant,
  getInvocationActivity,
  getInvocationChanges,
} from './api';
import type { ActivityEntry, ActivitySource, DreamChange } from './api';

// MemoryInvocationPanel fills the manifest's `invocation.panel` slot: the console
// renders it under one run and hands it that run's id and the agent it ran — the
// agent's id (metadata.name, like a-5950e4c3) is also the mem0 user_id its
// memories live under.
//
// It answers "what did this run do with its memory": each search, store and list
// the run made, with the query or content it asked with and how much came back.
// The route says which of the two kinds of evidence it is showing — the rows the
// plugin logged itself, or calls read back out of the run's transcript because the
// run predates this plugin — and the panel labels the second kind, because an
// operator who reads a reconstructed call as the plugin's own log is trusting the
// wrong evidence (review focus 5).
//
// A run has one agent, so the agent is not a column: it appears where the panel
// has to say something about the run without any rows to point at — the empty
// list. A failed call is a Notice inside the slot rather than a throw, which would
// land in the console's boundary and take the rest of the run's page with it.
export interface MemoryInvocationPanelProps {
  invocationId: string;
  agentName: string;
}

// An entry plus the key the register rows it by. The id is the activity row's id
// and is 0 for every call read out of a transcript, so the id alone cannot key a
// list of them: the position in the answer is what makes each one distinct.
type ActivityRow = ActivityEntry & { rowKey: string };

export function MemoryInvocationPanel({
  invocationId,
  agentName,
}: MemoryInvocationPanelProps) {
  const { api } = usePluginContext();

  // `source` is null until the route has answered: the label depends on which of
  // the two sources replied, and an answer nobody has read yet is neither.
  const [source, setSource] = useState<ActivitySource | null>(null);
  const [entries, setEntries] = useState<ActivityRow[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [changes, setChanges] = useState<DreamChange[]>([]);

  // One read per run the console names. The flag is what keeps a fast run from
  // having its answer overwritten by the slow one that came before it.
  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    getInvocationActivity(api, invocationId)
      .then((response) => {
        if (!cancelled) {
          setSource(response.source);
          setEntries(
            response.entries.map((entry, index) => ({
              ...entry,
              rowKey: String(index),
            })),
          );
        }
      })
      .catch((rejected: unknown) => {
        if (!cancelled) {
          setSource(null);
          setEntries([]);
          setError(
            failureMessage(rejected, "Could not load this run's memory calls"),
          );
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    // What a dream run changed. Most runs changed nothing, and a failure here must not
    // turn the memory calls above into an error: the section is simply absent.
    setChanges([]);
    getInvocationChanges(api, invocationId)
      .then((response) => {
        if (!cancelled) setChanges(response.changes);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [api, invocationId]);

  return (
    <Panel
      title="Memory"
      right={
        source === 'transcript' ? (
          <Tag variant="stale">from transcript</Tag>
        ) : undefined
      }
      className="memory-invocation-panel"
    >
      {error !== null && <Notice variant="err">{error}</Notice>}
      {loading ? (
        <p className="memory-status text-muted">Loading…</p>
      ) : (
        <RegisterTable
          rows={entries}
          columns={activityColumns}
          rowKey={(row: ActivityRow) => row.rowKey}
          emptyLabel={`${agentName} used no memory in this run.`}
        />
      )}
      {changes.length > 0 && <DreamChanges changes={changes} />}
    </Panel>
  );
}

// The three things a dream does to a memory, in the order they read best: what was
// merged, what was sharpened, and — last, because it is the one to double-check — what
// was forgotten.
const changeGroups = [
  { title: 'Merged', tool: 'merge_memories' },
  { title: 'Sharpened', tool: 'update_memory' },
  { title: 'Forgotten', tool: 'delete_memories' },
] as const;

function DreamChanges({ changes }: { changes: DreamChange[] }) {
  return (
    <section className="memory-dream-changes">
      <h3>Dream changes</h3>
      {changeGroups.map((group) => {
        const rows = changes.filter((change) => change.tool === group.tool);
        if (rows.length === 0) return null;
        return (
          <div key={group.tool}>
            <h4>{`${group.title} (${rows.length})`}</h4>
            <ul>
              {rows.map((change) => (
                <li key={change.id}>
                  <details>
                    <summary>{change.reason}</summary>
                    <p>
                      <strong>Before</strong> {change.before}
                    </p>
                    <p>
                      <strong>After</strong>{' '}
                      {change.after === '' ? '(removed)' : change.after}
                    </p>
                  </details>
                </li>
              ))}
            </ul>
          </div>
        );
      })}
    </section>
  );
}

// One memory call, as the register reads it: which tool, what it asked with (the
// log truncates the text to 500 characters, so a long query arrives shortened and
// says so by being short), whether it worked, how many results came back, and when.
// The tool name is shown as the log wrote it — including the old `mem0_` names a
// reconstructed run carries — because the name is how an operator tells the two
// sources of a run apart. A call that failed keeps its row with no count, because
// the attempt is the fact and the count is not known: a 0 here would read as "it
// searched and found nothing", which is a different claim.
const activityColumns = [
  { key: 'call', header: 'Call', cell: (row: ActivityRow) => row.tool },
  {
    key: 'text',
    header: 'Query or content',
    cell: (row: ActivityRow) => row.text,
  },
  {
    key: 'status',
    header: 'Status',
    cell: (row: ActivityRow) =>
      row.ok ? (
        <Dot state="ok" aria-label="ok" />
      ) : (
        <span className="memory-failure cluster gap-sm">
          <Dot state="err" aria-label="failed" />
          {row.error}
        </span>
      ),
  },
  {
    key: 'results',
    header: 'Results',
    cell: (row: ActivityRow) => (row.ok ? String(row.resultCount) : '—'),
  },
  {
    key: 'when',
    header: 'When',
    cell: (row: ActivityRow) => formatInstant(row.at),
  },
];
