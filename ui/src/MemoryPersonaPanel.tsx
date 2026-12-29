import {
  Notice,
  Panel,
  RegisterTable,
  usePluginContext,
} from '@ainsel/plugin-sdk';
import { useEffect, useState } from 'react';
import {
  agentLabel,
  failureMessage,
  formatInstant,
  getPersonaSummary,
} from './api';
import type { AgentSummary } from './api';

// MemoryPersonaPanel fills the manifest's `persona.panel` slot: the console renders it
// under one persona and hands it the persona's id.
//
// It answers "of the agents that run with this persona, which ones actually reach
// their memory". A persona is a prompt shared by any number of agents, and each of
// them has its own mem0 user_id (its agent id, metadata.name, like a-5950e4c3), so a
// persona that reads well in review can be attached to agents that never search or
// store anything. The counts come from this plugin's own activity log, so an agent
// that used memory before a mem0 reset still shows up here with its numbers.
//
// The route names the agents; the panel keeps that order. Which agents use a persona
// is the hub's fact, and the hub lists them in its own order — re-sorting by count
// would be an ordering claim neither the route nor the hub made.
//
// A persona with no agents and a persona that does not exist answer the same way (the
// hub has no persona→agents route, so the route cannot tell them apart), and the empty
// list says nothing about which. A failed read is a Notice inside the slot rather than
// a throw, which would land in the console's boundary and take the persona's page.
export interface MemoryPersonaPanelProps {
  personaId: string;
}

export function MemoryPersonaPanel({ personaId }: MemoryPersonaPanelProps) {
  const { api } = usePluginContext();

  // Null until the route answers: there is no row to draw yet, and no persona to name
  // in an empty list — the route echoes it back for exactly that case.
  const [persona, setPersona] = useState<string | null>(null);
  const [agents, setAgents] = useState<AgentSummary[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);

  // One read per persona the console names. The flag is what keeps a fast persona from
  // having its answer overwritten by the slow one that came before it.
  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    getPersonaSummary(api, personaId)
      .then((response) => {
        if (!cancelled) {
          setPersona(response.persona);
          setAgents(response.agents);
        }
      })
      .catch((rejected: unknown) => {
        if (!cancelled) {
          setPersona(null);
          setAgents([]);
          setError(
            failureMessage(
              rejected,
              "Could not load this persona's memory use",
            ),
          );
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [api, personaId]);

  return (
    <Panel title="Memory" className="memory-persona-panel">
      {error !== null && <Notice variant="err">{error}</Notice>}
      {loading ? (
        <p className="memory-status text-muted">Loading…</p>
      ) : (
        <RegisterTable
          rows={agents}
          columns={agentColumns}
          rowKey={(summary: AgentSummary) => summary.agent}
          emptyLabel={`${persona ?? personaId} has no agent using memory.`}
        />
      )}
    </Panel>
  );
}

// One agent of this persona, as the register reads it: the same three counts the
// overview row carries, so a number means one thing in both places, and the moment
// it last used any of it. An agent that never did is a row of
// zeroes and an em dash — "never", which is not the same as "not counted".
const agentColumns = [
  {
    key: 'agent',
    header: 'Agent',
    cell: (summary: AgentSummary) => agentLabel(summary),
  },
  {
    key: 'searches',
    header: 'Searches',
    cell: (summary: AgentSummary) => String(summary.searches),
  },
  {
    key: 'stores',
    header: 'Stores',
    cell: (summary: AgentSummary) => String(summary.stores),
  },
  {
    key: 'lists',
    header: 'Lists',
    cell: (summary: AgentSummary) => String(summary.lists),
  },
  {
    key: 'last',
    header: 'Last use',
    cell: (summary: AgentSummary) => formatInstant(summary.lastUsed),
  },
];
