import { Markdown, RegisterTable } from '@ainsel/plugin-sdk';
import { formatInstant } from './api';
import type { Memory } from './api';

// MemoryList is one agent's memories as a register: the Memories page and the agent
// page's Memory panel show the same rows, so they share this rather than keep two
// column lists in step. What to say when there are none is the caller's — only it
// knows whether that is "choose an agent", "nothing matched" or "not wired".
export interface MemoryListProps {
  memories: Memory[];
  trackingSince: string | null;
  emptyLabel: string;
}

export function MemoryList({
  memories,
  trackingSince,
  emptyLabel,
}: MemoryListProps) {
  return (
    <RegisterTable
      rows={memories}
      columns={memoryColumns(trackingSince)}
      rowKey={(memory: Memory) => memory.id}
      emptyLabel={emptyLabel}
    />
  );
}

// One memory, as the register reads it: the content is what the operator came
// to read, so it is the wide column and it is markdown; created and updated are
// the two moments mem0 dates a memory by, and a memory mem0 did not date shows
// the em dash rather than a made-up time or an empty cell. The recalled column
// is how often this agent's own searches handed the memory back and when last —
// a memory that never was says so in words, since a bare 0 beside an empty date
// would read as a column that failed to load. The page has no relative-time
// helper, so the moment is dated the way created and updated are.
//
// "Never" is only true for a memory that existed while recalls were being recorded.
// One created before recallTrackingSince (or one mem0 did not date) may have been
// recalled before anything counted, so it reads "Not recalled since <start>".
function neverRecalledLabel(
  memory: Memory,
  trackingSince: string | null,
): string {
  if (trackingSince === null) return 'Never recalled';
  const started = Date.parse(trackingSince);
  const created =
    memory.createdAt === null ? Number.NaN : Date.parse(memory.createdAt);
  if (Number.isNaN(created) || created < started) {
    return `Not recalled since ${formatInstant(trackingSince)}`;
  }
  return 'Never recalled';
}

const memoryColumns = (trackingSince: string | null) => [
  {
    key: 'content',
    header: 'Content',
    cell: (memory: Memory) => (
      <Markdown source={memory.memory} className="memory-content" />
    ),
  },
  {
    key: 'created',
    header: 'Created',
    cell: (memory: Memory) => formatInstant(memory.createdAt),
  },
  {
    key: 'updated',
    header: 'Updated',
    cell: (memory: Memory) => formatInstant(memory.updatedAt),
  },
  {
    key: 'recalled',
    header: 'Recalled',
    cell: (memory: Memory) =>
      !memory.recalls ? (
        <span>{neverRecalledLabel(memory, trackingSince)}</span>
      ) : (
        <>
          <span>{`Recalled ${memory.recalls}×`}</span>{' '}
          <span>{formatInstant(memory.lastRecalledAt)}</span>
        </>
      ),
  },
];
