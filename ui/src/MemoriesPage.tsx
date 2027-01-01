import {
  Button,
  Input,
  Notice,
  Select,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useCallback, useEffect, useRef, useState } from 'react';
import { failureMessage, getMemories, getSummaries } from './api';
import { agentLabel } from './api';
import type { Memory, SummaryAgent } from './api';
import { MemoryList } from './MemoryList';

// MemoriesPage fills the manifest's page "/", which the console mounts at
// /p/memory. A page is reached by the name in ui.pages[].component, so this
// export is what makes that name real — and a page takes no props: everything
// it knows about the caller comes from `usePluginContext()`.
//
// The view is a picker, a search box, and a list. The picker is the hub's
// agents as /summaries answers them (every agent the caller may read, with
// its activity and stored-memory counts). Agents with memories come first;
// agents without memories stay visible at the bottom, disabled and marked
// `no memory use`, so an operator can see which agents have nothing to show.
// Choosing an agent lists its memories; typing a query and searching asks the
// same route with `q`, which answers the way the search tool would. The list
// itself is the console's register table, and each memory's content is markdown
// because that is what mem0 stores.
//
// The picker is a snapshot, and a snapshot goes stale: an agent deleted while
// the page sits open stays in a list nobody re-reads, and the operator who picks
// it is led to the empty answer an unknown agent gets. So the snapshot refreshes
// when the picker is used (focus on the `Agent` select re-asks `/summaries`), and
// a selection that has left the refreshed list is dropped — the table cleared
// with it, because rows under a select that no longer offers their agent are
// worse than an empty register.
//
// Every call rides `usePluginContext().api`, the client the console binds to
// this plugin's api path, through the typed helpers in ./api — so a failure
// arrives as a rejection carrying the HTTP status and the phrase the backend
// answered with, and that phrase is what the Notice says. Which of the two it
// was matters: this page asks mem0 for the list and the hub for the picker, so
// a 502 on its own names neither of them. Neither is allowed to throw: a throw
// lands in the console's error boundary and takes the whole page, while a
// Notice leaves the rest of it rendered.
export function MemoriesPage() {
  const { api } = usePluginContext();

  // The picker's rows and, separately, why they might not be there: a failed
  // overview is the picker's problem, not the list's.
  const [agents, setAgents] = useState<SummaryAgent[]>([]);
  const [agentsError, setAgentsError] = useState<string | null>(null);

  // The chosen agent, the text in the box, and the query actually searched.
  // The last two are separate so typing does not fetch: only pressing Search
  // (or Enter) commits the draft, and an empty draft committed is a list, not
  // a search for the empty string.
  const [agent, setAgent] = useState('');
  const [draft, setDraft] = useState('');
  const [query, setQuery] = useState('');

  const [memories, setMemories] = useState<Memory[]>([]);
  const [memoriesError, setMemoriesError] = useState<string | null>(null);
  const [trackingSince, setTrackingSince] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  // The picker as it stands, readable from a callback that outlived the render
  // it was created in — the memories fetch below asks this whether the agent it
  // is about to answer for is still one the page offers.
  const latestAgents = useRef<SummaryAgent[]>([]);

  // The overview is asked for when the client arrives and again whenever the
  // operator reaches for the picker. `loadSummaries` is the one read; the
  // request sequence is what makes overlapping answers safe — a refresh started
  // later must not be overwritten by an earlier one that answers slower, which
  // is the same rule the memories fetch below keeps with its cancel flag.
  const request = useRef(0);
  const loadSummaries = useCallback(() => {
    const seq = ++request.current;
    getSummaries(api)
      .then((response) => {
        if (seq !== request.current) return;
        latestAgents.current = response.agents;
        setAgents(response.agents);
        setAgentsError(null);
      })
      .catch((error: unknown) => {
        // The options stay as they were: a picker that cannot refresh keeps
        // offering what it last knew, and says the read failed above them.
        if (seq === request.current)
          setAgentsError(failureMessage(error, 'Could not load the agents'));
      });
  }, [api]);

  useEffect(() => {
    loadSummaries();
  }, [loadSummaries]);

  // A selection the refreshed list no longer contains is not a selection: keep
  // it and the page goes on querying an agent nobody can name anymore, showing
  // its answer under a picker that never offered it. The table belongs to that
  // choice, so it goes with it — the same clearing a failed read already does.
  useEffect(() => {
    if (agent === '') return;
    if (agents.some((summary) => summary.agent === agent)) return;
    setAgent('');
    setDraft('');
    setQuery('');
    setMemories([]);
    setTrackingSince(null);
    setMemoriesError(null);
  }, [agents, agent]);

  // One fetch per (agent, committed query). Without an agent there is no
  // question to ask: memories belong to an agent, and the route refuses an
  // empty one. The cancel flag is why a fast agent chosen before a slow one
  // cannot have its answer overwritten by the slow one's.
  useEffect(() => {
    if (agent === '') {
      setMemories([]);
      setTrackingSince(null);
      setMemoriesError(null);
      return;
    }
    let cancelled = false;
    setLoading(true);
    setMemoriesError(null);
    getMemories(api, { agent, q: query === '' ? undefined : query })
      .then((response) => {
        if (cancelled) return;
        // A refresh can prune this choice while its read is still in flight. The
        // answer belongs to an agent the picker no longer offers, and rows for it
        // under an empty select are the stale register this page exists to avoid.
        if (!latestAgents.current.some((summary) => summary.agent === agent))
          return;
        setMemories(response.memories);
        setTrackingSince(response.recallTrackingSince ?? null);
        setMemoriesError(null);
      })
      .catch((error: unknown) => {
        if (cancelled) return;
        // Pruned while this read was in flight: the prune effect already cleared
        // the register and the selection, so this error is about a question the
        // page no longer asks — dropping it is right, not silence by accident.
        if (!latestAgents.current.some((summary) => summary.agent === agent))
          return;
        // And the rows go with the answer that failed. They belong to the agent that was
        // chosen before this one, and a table left under "could not load" reads as the
        // current agent's: the honest answer is an empty register beside the notice, as in
        // the panels that clear their rows the same way.
        setMemories([]);
        setTrackingSince(null);
        setMemoriesError(failureMessage(error, 'Could not load the memories'));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [api, agent, query]);

  // Partition stably: agents with memories keep their relative order first,
  // and empty agents keep theirs at the bottom. The option value stays the id;
  // only the label and disabled state describe the stored-memory count.
  const options = [
    ...agents.filter((summary) => summary.memories > 0),
    ...agents.filter((summary) => summary.memories === 0),
  ].map((summary) => ({
    value: summary.agent,
    label:
      summary.memories === 0
        ? `${agentLabel(summary)} (no memory use)`
        : agentLabel(summary),
    disabled: summary.memories === 0,
  }));

  const search = () => setQuery(draft.trim());

  return (
    <div className="memory-page stack">
      {agentsError !== null && <Notice variant="err">{agentsError}</Notice>}
      <div className="memory-controls cluster">
        <Select
          aria-label="Agent"
          value={agent}
          onChange={(next: string) => {
            setAgent(next);
            setDraft('');
            setQuery('');
          }}
          // Reaching for the picker is the moment freshness matters, and the
          // only one the page can observe: focus asks once, not every render or
          // keystroke.
          onFocus={loadSummaries}
          options={options}
          emptyLabel="Select an agent"
        />
        <Input
          className="memory-search grow"
          aria-label="Search memories"
          value={draft}
          onChange={(event: { target: { value: string } }) =>
            setDraft(event.target.value)
          }
          onKeyDown={(event: { key: string }) => {
            if (event.key === 'Enter') search();
          }}
          placeholder="Search this agent's memories"
          disabled={agent === ''}
        />
        <Button variant="primary" disabled={agent === ''} onClick={search}>
          Search
        </Button>
      </div>
      {memoriesError !== null && <Notice variant="err">{memoriesError}</Notice>}
      {loading ? (
        <p className="memory-status text-muted">Loading…</p>
      ) : (
        <MemoryList
          memories={memories}
          trackingSince={trackingSince}
          emptyLabel={
            memoriesError !== null
              ? 'Nothing loaded.'
              : agent === ''
                ? 'Choose an agent to see its memories.'
                : query === ''
                  ? 'This agent has no memories yet.'
                  : `Nothing matched “${query}”.`
          }
        />
      )}
    </div>
  );
}
