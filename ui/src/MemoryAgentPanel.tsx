import {
  Button,
  Input,
  Notice,
  Panel,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useEffect, useRef, useState } from 'react';
import { failureMessage, getEligibility, getMemories } from './api';
import type { Ineligible, Memory } from './api';
import { MemoryList } from './MemoryList';

// MemoryAgentPanel fills the manifest's `agent.panel` slot: the Memory tab on an agent's
// page in the console. The console hands it `agentName`, which is the agent's resource id
// (the agent workspace passes `agent.id`) — the same id memories are filed under.
//
// It is the Memories page with the picker already answered: the same rows (MemoryList),
// the same route (GET /memories, which applies the caller's visibility check), a search
// box, and a "Show more" that raises the route's limit a page at a time up to its cap.
//
// An empty list is ambiguous — an agent with nothing remembered yet, or one the plugin
// never gave memory. For an admin the panel asks /setup/eligibility once the list comes
// back empty and says which; everyone else gets the plain empty state, because that route
// is the Setup page's and refuses them.
export interface MemoryAgentPanelProps {
  agentName: string;
}

// pageSize is the route's own default; maxLimit is its cap.
const pageSize = 20;
const maxLimit = 100;

export function MemoryAgentPanel({ agentName }: MemoryAgentPanelProps) {
  const { api, user } = usePluginContext();
  const agent = agentName;

  const [draft, setDraft] = useState('');
  const [query, setQuery] = useState('');
  const [limit, setLimit] = useState(pageSize);

  const [memories, setMemories] = useState<Memory[]>([]);
  const [trackingSince, setTrackingSince] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [ineligible, setIneligible] = useState<Ineligible | null>(null);

  // Invalidate the previous agent's request as soon as its slot changes. The
  // effect below also starts a new sequence; this covers the brief render before
  // that effect runs, when the old rows would otherwise still be on screen.
  const request = useRef(0);

  // A different agent is a different question: start it from the top and clear
  // the register belonging to the previous one.
  useEffect(() => {
    request.current += 1;
    setDraft('');
    setQuery('');
    setLimit(pageSize);
    setMemories([]);
    setTrackingSince(null);
    setError(null);
    setIneligible(null);
  }, [agent]);

  useEffect(() => {
    const seq = ++request.current;
    let cancelled = false;
    setLoading(true);
    setError(null);
    getMemories(api, { agent, q: query === '' ? undefined : query, limit })
      .then((response) => {
        if (cancelled || seq !== request.current) return;
        setMemories(response.memories);
        setTrackingSince(response.recallTrackingSince ?? null);
      })
      .catch((rejected: unknown) => {
        if (cancelled || seq !== request.current) return;
        // The rows belong to the answer that failed; an empty register beside the
        // notice is the honest picture, as on the Memories page.
        setMemories([]);
        setTrackingSince(null);
        setError(failureMessage(rejected, 'Could not load the memories'));
      })
      .finally(() => {
        if (!cancelled && seq === request.current) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [api, agent, query, limit]);

  // Why the list is empty, for an admin: only an unfiltered, successful, empty list
  // asks, so a search that matched nothing is not mistaken for an agent without memory.
  const unfilteredEmpty =
    !loading && error === null && query === '' && memories.length === 0;
  useEffect(() => {
    setIneligible(null);
    if (!unfilteredEmpty || !user.isAdmin) return;
    let cancelled = false;
    getEligibility(api)
      .then((response) => {
        if (cancelled) return;
        setIneligible(
          response.ineligible.find((row) => row.agentId === agent) ?? null,
        );
      })
      .catch(() => {
        // The reason is a hint on top of the empty state, not the panel's answer:
        // a failed read leaves the plain empty state rather than a second error.
      });
    return () => {
      cancelled = true;
    };
  }, [api, agent, unfilteredEmpty, user.isAdmin]);

  const search = () => {
    setLimit(pageSize);
    setQuery(draft.trim());
  };

  const emptyLabel =
    error !== null
      ? 'Nothing loaded.'
      : query !== ''
        ? `Nothing matched “${query}”.`
        : ineligible !== null
          ? `This agent does not get memory: ${reasonText(ineligible)}.`
          : 'This agent has no memories yet.';

  // A full page may have more behind it; a short one is everything there is.
  const mayHaveMore = !loading && memories.length >= limit && limit < maxLimit;

  return (
    <Panel title="Memory" className="memory-agent-panel">
      <div className="stack">
        <div className="memory-controls cluster gap-sm">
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
          />
          <Button variant="primary" onClick={search}>
            Search
          </Button>
        </div>
        {error !== null && <Notice variant="err">{error}</Notice>}
        {loading ? (
          <p className="memory-status text-muted">Loading…</p>
        ) : (
          <MemoryList
            memories={memories}
            trackingSince={trackingSince}
            emptyLabel={emptyLabel}
          />
        )}
        {mayHaveMore && (
          <Button
            onClick={() =>
              setLimit((current) => Math.min(current + pageSize, maxLimit))
            }
          >
            Show more
          </Button>
        )}
      </div>
    </Panel>
  );
}

// reasonText is the eligibility reason in the words the Setup page uses for it.
function reasonText(row: Ineligible): string {
  switch (row.reason) {
    case 'excluded':
      return 'it is excluded from memory for all';
    case 'no group access':
      return "the plugin has no access to the agent's group";
    case 'dreamer':
      return 'it is a dreamer, which only has the dream tools';
    case 'managed elsewhere':
      return row.managedBy
        ? `its memory is managed by ${row.managedBy}`
        : 'its memory is managed elsewhere';
    case 'no image':
      return 'it has no agent image to wire';
    default:
      return row.reason;
  }
}
