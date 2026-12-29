// Package activity keeps the plugin's own log of memory use: one row per agent
// tool call, and the three reads built on top of it — the calls of one run, the
// recent calls of one agent, and the per-agent counts the overview shows.
//
// It exists because neither mem0 nor AInsel can answer those questions. mem0
// stores memories, not the calls that made or found them, and it knows nothing
// about invocations; AInsel's invocations know that a run happened and what its
// transcript contains, but not which of its tool calls were memory calls — which
// is why the console's invocation view reads this log first and only falls back
// to the transcript for runs made before the plugin existed.
//
// The log is append-only and holds no secret: the text column keeps a bounded
// slice of the query or content the agent passed, and the credential that
// authorised the call is never stored. Nothing here is authoritative — lose the
// file and the memories are untouched, only the history of using them is gone.
package activity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	// The pure-Go SQLite driver; the plugin image is distroless with CGO off.
	_ "modernc.org/sqlite"
)

// dbFileName is the SQLite file inside the directory given to Open. The chart
// mounts a volume at that directory, which is what makes the history survive a
// pod restart.
const dbFileName = "memory.db"

// MaxTextRunes is how much of a query or content the log keeps. An agent can
// hand the tools a whole document, and the log is not the place to hold on to it:
// the row is there to say what the call was about, and 500 characters of it is
// enough to read the run back. The bound is a rune count, so the truncation is
// the same length in every script.
const MaxTextRunes = 500

// schema is the whole database: the activity rows and the two indexes the reads
// need, then the recall rows and their index, the dream change log and its two
// indexes, and the meta table that holds the plugin-wide recall tracking start. Every statement is CREATE ... IF NOT EXISTS
// or INSERT OR IGNORE, so a database written before recall existed opens here
// unchanged and gains the new tables without a migration. `at` is a UTC timestamp
// in nanoseconds rather than text, so ordering and the since window are integer
// comparisons that no locale or layout can confuse. `id` is the rowid: the calls
// of one run are read back in time order, and the two calls made in the same
// millisecond are ordered by arrival.
const schema = `
CREATE TABLE IF NOT EXISTS activity (
	id            INTEGER PRIMARY KEY,
	agent         TEXT    NOT NULL,
	invocation_id TEXT    NOT NULL,
	tool          TEXT    NOT NULL,
	text          TEXT    NOT NULL,
	result_count  INTEGER NOT NULL,
	ok            INTEGER NOT NULL,
	error         TEXT    NOT NULL,
	at            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS activity_invocation ON activity (invocation_id, at, id);
CREATE INDEX IF NOT EXISTS activity_agent ON activity (agent, at, id);
CREATE TABLE IF NOT EXISTS recall (
	id            INTEGER PRIMARY KEY,
	activity_id   INTEGER NOT NULL DEFAULT 0,
	agent         TEXT    NOT NULL,
	memory_id     TEXT    NOT NULL,
	invocation_id TEXT    NOT NULL,
	rank          INTEGER NOT NULL,
	at            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS recall_agent_memory ON recall (agent, memory_id, at);
CREATE INDEX IF NOT EXISTS recall_invocation ON recall (invocation_id, at, id);
CREATE TABLE IF NOT EXISTS dream_changes (
	id            INTEGER PRIMARY KEY,
	dreamer       TEXT    NOT NULL,
	target        TEXT    NOT NULL,
	invocation_id TEXT    NOT NULL,
	tool          TEXT    NOT NULL,
	memory_id     TEXT    NOT NULL,
	before        TEXT    NOT NULL,
	after         TEXT    NOT NULL,
	reason        TEXT    NOT NULL,
	at            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS dream_changes_invocation ON dream_changes (invocation_id, at, id);
CREATE INDEX IF NOT EXISTS dream_changes_dreamer ON dream_changes (dreamer, tool, at);
CREATE INDEX IF NOT EXISTS dream_changes_target ON dream_changes (target, tool, at);
CREATE TABLE IF NOT EXISTS memory_counts (
	agent     TEXT    NOT NULL,
	at        INTEGER NOT NULL,
	n         INTEGER NOT NULL,
	recalled30 INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_counts_agent ON memory_counts (agent, at);
CREATE INDEX IF NOT EXISTS memory_counts_at ON memory_counts (at);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT OR IGNORE INTO meta (key, value) VALUES ('recall_tracking_since', CAST(strftime('%s','now') AS INTEGER) * 1000000000);`

// Entry is one call: which agent made it (its resource id — the credential
// subject minus the agent: prefix, which is also the mem0 user_id), which run it
// belongs to (empty when the runtime sent no invocation id), which tool ran, what
// it was asked, how much came back, and whether it worked. A failed call is a row
// too: the log's whole purpose is answering what happened, and "mem0 was down" is
// an answer.
type Entry struct {
	// ID is assigned by the store. A caller records an entry without one and
	// learns it from whichever read returns the row.
	ID int64
	// Agent is the agent whose memory this was — for an operator call, the
	// agent whose memory was looked at.
	Agent        string
	InvocationID string
	Tool         string
	// Text is the query or the content of the call, truncated to MaxTextRunes
	// by Record; reading it back therefore never exceeds that.
	Text        string
	ResultCount int
	OK          bool
	Error       string
	// At is when the call happened. Record stores it in UTC and the reads
	// return it in UTC; left zero, Record stamps the row with the time it
	// arrived.
	At time.Time
}

// Store holds the one open database handle. It is safe for concurrent use, and
// not because database/sql spreads queries over connections: the handle is capped
// at a single open connection, so every query — reads included — waits behind the
// one before it. That is what makes a SQLite file with one writer safe here: there
// is never a second writer to contend with, and no deadlock to design around.
type Store struct {
	db *sql.DB
}

// Open opens the store in dir, creating the directory and the schema if they are
// not there yet — the state on a fresh install, where the volume is empty.
func Open(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("activity: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("activity: cannot create dir %q: %w", dir, err)
	}

	// busy_timeout makes a write that finds the file locked wait for the lock
	// to clear instead of failing on the spot.
	db, err := sql.Open("sqlite", filepath.Join(dir, dbFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("activity: cannot open database in %q: %w", dir, err)
	}
	// One connection, not a pool: SQLite has a single writer, and a query that
	// waits for the write lock on a second connection is exactly the deadlock a
	// pool invites.
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(context.Background(), schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("activity: cannot create schema in %q: %w", dir, err)
	}
	return &Store{db: db}, nil
}

// Close releases the database handle. Open pairs with it; leaving it open only
// leaks the file on exit.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("activity: cannot close database: %w", err)
	}
	return nil
}

// recordWriteTimeout bounds a write of one row. Callers deliberately detach the
// row from their own lifetime (a disconnected agent must not lose the row the
// mem0 write already made), which leaves the write with no deadline of the
// caller's — and with one pooled connection, an unbounded write holds up every
// read behind it, the invocation panel included. Two seconds is the store's own
// answer to "how long may the log take", so the guarantee that recording never
// holds an answer hostage lives here rather than with each caller's judgement.
const recordWriteTimeout = 2 * time.Second

// Record appends one call to the log. Text is truncated to MaxTextRunes on the
// way in, so a 100 KB document cannot become a 100 KB row — the caller sends the
// full text to mem0 and logs the same call with a readable slice of it.
//
// The write runs on the caller's values and not the caller's cancellation: it
// outlives a caller that hangs up, and gives up on its own after
// recordWriteTimeout — a row the database will not take in time is dropped with
// an error, not left blocking the single connection for everyone behind it.
//
// Recording never rejects a row: an empty agent or an unknown tool is still
// evidence of a call, and a tool handler that has to branch on whether the log
// liked its entry is a handler that stops calling the log.
func (s *Store) Record(ctx context.Context, e Entry) error {
	_, err := s.RecordReturningID(ctx, e)
	return err
}

// RecordReturningID is Record for the caller that has to point at the row it
// wrote: a search hangs its recalls on the activity row of the search itself, so
// it needs that row's id. It has Record's write bound and never-rejects rule; on
// an error the id is zero.
func (s *Store) RecordReturningID(ctx context.Context, e Entry) (int64, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWriteTimeout)
	defer cancel()

	at := e.At
	if at.IsZero() {
		at = time.Now()
	}
	ok := int64(0)
	if e.OK {
		ok = 1
	}

	const q = `
INSERT INTO activity (agent, invocation_id, tool, text, result_count, ok, error, at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);`
	res, err := s.db.ExecContext(ctx, q,
		e.Agent, e.InvocationID, e.Tool, truncateRunes(e.Text), e.ResultCount, ok, e.Error,
		at.UTC().UnixNano())
	if err != nil {
		return 0, fmt.Errorf("activity: cannot record a %s call for agent %q: %w", e.Tool, e.Agent, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("activity: cannot read the id of the %s call row for agent %q: %w", e.Tool, e.Agent, err)
	}
	return id, nil
}

// entryColumns lists the columns in the order scanEntries reads them.
const entryColumns = `id, agent, invocation_id, tool, text, result_count, ok, error, at`

// ByInvocation returns the calls of one run in the order they happened — the
// timeline the invocation view shows. Unknown id, and the empty id of a runtime
// that sent none, answer with no rows rather than with the whole log.
func (s *Store) ByInvocation(ctx context.Context, id string) ([]Entry, error) {
	if id == "" {
		return []Entry{}, nil
	}
	q := fmt.Sprintf(`SELECT %s FROM activity WHERE invocation_id = ? ORDER BY at, id;`, entryColumns)
	return s.scanEntries(ctx, q, id)
}

// ByAgent returns an agent's calls, newest first — the recent activity the
// operator's activity tool answers with. limit bounds the page; a limit of zero
// or less asks for all of them, for the caller that wants the agent's whole
// history instead of a page.
func (s *Store) ByAgent(ctx context.Context, agent string, limit int) ([]Entry, error) {
	if agent == "" {
		return []Entry{}, nil
	}
	q := fmt.Sprintf(`SELECT %s FROM activity WHERE agent = ? ORDER BY at DESC, id DESC`, entryColumns)
	args := []any{agent}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return s.scanEntries(ctx, q+`;`, args...)
}

// scanEntries runs a query over the activity table and reads the rows into
// entries. It answers an empty slice, never nil, for no rows: the callers marshal
// the result, and a nil slice would become null where the console expects a list.
func (s *Store) scanEntries(ctx context.Context, q string, args ...any) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read the log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entries := []Entry{}
	for rows.Next() {
		var (
			e  Entry
			ok int64
			at int64
		)
		if err := rows.Scan(&e.ID, &e.Agent, &e.InvocationID, &e.Tool, &e.Text,
			&e.ResultCount, &ok, &e.Error, &at); err != nil {
			return nil, fmt.Errorf("activity: cannot read a log entry: %w", err)
		}
		e.OK = ok != 0
		e.At = time.Unix(0, at).UTC()
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot read the log: %w", err)
	}
	return entries, nil
}

// AgentSummary is what one agent has done with its memory: the calls counted by
// verb, and when it last used any of it. The counters and LastUsed are the
// agent's own calls only: an operator browsing an agent's memories files a row
// under the agent whose memory was read, and those reads are not the agent
// using its memory — on a shared install every browse of every agent would
// otherwise be credited to the agents being browsed. LastUsed is nil for an
// agent that has no calls of its own in the window, which the overview shows as
// "never" — an absence the UI must be able to tell apart from a call it did not
// count.
type AgentSummary struct {
	Agent    string
	Searches int
	Stores   int
	Lists    int
	LastUsed *time.Time
}

// Summaries counts each of the named agents' calls since then, and answers one
// row per name in the order asked — including the agents with nothing to count,
// whose zero rows are what let the overview list every agent rather than only the
// ones that happen to have used memory. A name asked twice is answered once.
//
// An agent named here but not in the log is not an error and does not leak
// anything: visibility is not this store's business, and the caller has already
// filtered the list through what its credential may see.
func (s *Store) Summaries(ctx context.Context, agents []string, since time.Time) ([]AgentSummary, error) {
	want := uniqueNames(agents)
	if len(want) == 0 {
		return []AgentSummary{}, nil
	}

	// Grouped by tool in SQL rather than counted over raw rows: an active agent
	// has many rows and the overview asks about every agent at once. MAX(at) is
	// per agent, not per tool, so the grouped rows still carry the one fact the
	// counters cannot — when this agent last used memory at all.
	q := fmt.Sprintf(`
SELECT agent, tool, COUNT(*), MAX(at)
FROM activity
WHERE at >= ? AND agent IN (%s)
GROUP BY agent, tool;`, strings.TrimSuffix(strings.Repeat("?, ", len(want)), ", "))

	args := make([]any, 0, len(want)+1)
	args = append(args, since.UTC().UnixNano())
	for _, a := range want {
		args = append(args, a)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot summarise agents: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sums := map[string]*AgentSummary{}
	for rows.Next() {
		var (
			agent  string
			tool   string
			calls  int
			lastAt int64
		)
		if err := rows.Scan(&agent, &tool, &calls, &lastAt); err != nil {
			return nil, fmt.Errorf("activity: cannot summarise agents: %w", err)
		}
		sum := sums[agent]
		if sum == nil {
			sum = &AgentSummary{Agent: agent}
			sums[agent] = sum
		}
		// The counters and LastUsed follow one rule: a call counts for an agent
		// only if it is one of the agent's own tools. Operator reads (the
		// *_agent_memories mirrors) are filed under the agent whose memory was
		// read, and they are not that agent using its memory — so a tool this
		// mapping does not credit to the agent is skipped entirely, LastUsed
		// included, rather than being the one fact the counters cannot carry.
		col := columnFor(tool)
		if col == colNone {
			continue
		}
		switch col {
		case colSearches:
			sum.Searches += calls
		case colStores:
			sum.Stores += calls
		case colLists:
			sum.Lists += calls
		}
		last := time.Unix(0, lastAt).UTC()
		if sum.LastUsed == nil || last.After(*sum.LastUsed) {
			sum.LastUsed = &last
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot summarise agents: %w", err)
	}

	out := make([]AgentSummary, 0, len(want))
	for _, a := range want {
		if sum, ok := sums[a]; ok {
			out = append(out, *sum)
			continue
		}
		out = append(out, AgentSummary{Agent: a})
	}
	return out, nil
}

// The columns of AgentSummary a tool's calls can count toward. colNone is a tool
// that is not the agent using its own memory: an operator mirror reads another
// agent's memories, and an unknown tool is not a memory verb this summary
// counts. Neither moves an agent's counters.
const (
	colSearches = iota
	colStores
	colLists
	colNone
)

// columnFor maps a tool onto the column its calls count toward — the verbs the
// plugin's agent tools are named after: search_memories is a search, add_memory
// is a store, list_memories is a list. The operator mirrors (search_agent_memories
// and friends) map to colNone: they are filed under the agent whose memory an
// operator read, and that read is the operator's, not the agent's. Their rows
// stay in ByAgent, where the tool name is shown and the reader can tell whose
// call it was.
func columnFor(tool string) int {
	switch tool {
	case "search_memories":
		return colSearches
	case "add_memory":
		return colStores
	case "list_memories":
		return colLists
	default:
		return colNone
	}
}

// uniqueNames keeps the names in the order they were asked for, each once: the
// summary list follows the order the caller's own list had, and a duplicate would
// be the same row drawn twice.
func uniqueNames(agents []string) []string {
	seen := make(map[string]struct{}, len(agents))
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		// The empty name is not an agent. Record accepts it — a call can arrive
		// without one — so without this a caller asking about "" would be answered
		// with the counts of every nameless call, as if it had asked about a real
		// agent. ByInvocation and ByAgent already refuse it; this is the same rule.
		if a == "" {
			continue
		}
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	return out
}

// truncateRunes keeps the first MaxTextRunes characters of s. A rune count and
// not a byte count: the 100 KB an agent can hand the tools is as likely to be
// multibyte as not, and a cut by bytes can land inside a rune and leave the log
// holding half of one.
func truncateRunes(s string) string {
	if utf8.RuneCountInString(s) <= MaxTextRunes {
		return s
	}
	return string([]rune(s)[:MaxTextRunes])
}

// Change is one edit a dreamer made to another agent's memory: the rewrite, the
// merge, or the forget. Before is the memory's text as it stood, and it is the
// only way back, so it is stored whole. The change log is not the activity log:
// Record truncates text to MaxTextRunes because a row only has to say what a call
// was about, but a change row has to be able to undo the change, and a cut
// before-text cannot.
type Change struct {
	// ID is assigned by the store.
	ID           int64
	Dreamer      string
	Target       string
	InvocationID string
	// Tool is the dream tool that made the change: update_memory (sharpen),
	// merge_memories (the survivor and each absorbed memory), or delete_memories
	// (forget). Only delete_memories counts toward the forget cap.
	Tool     string
	MemoryID string
	// Before is the memory's text before the change, and After its text after it.
	// An absorbed or forgotten memory has an empty After.
	Before string
	After  string
	Reason string
	// At is when the change was made. Left zero, RecordChanges stamps the time it
	// arrived, as Record does.
	At time.Time
}

// RecordChanges appends the changes of one dream step in one transaction, so a
// merge that absorbed three memories is either all four rows (the survivor and
// the three) or none. A merge without its absorbed rows would leave a memory gone
// with no before-text to restore it from.
//
// Like Record, the write runs on the caller's values and not its cancellation,
// and gives up after recordWriteTimeout. An empty slice is a no-op.
func (s *Store) RecordChanges(ctx context.Context, cs []Change) error {
	if len(cs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWriteTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("activity: cannot record changes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `
INSERT INTO dream_changes (dreamer, target, invocation_id, tool, memory_id, before, after, reason, at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);`
	for _, c := range cs {
		at := c.At
		if at.IsZero() {
			at = time.Now()
		}
		if _, err := tx.ExecContext(ctx, q,
			c.Dreamer, c.Target, c.InvocationID, c.Tool, c.MemoryID, c.Before, c.After, c.Reason,
			at.UTC().UnixNano()); err != nil {
			return fmt.Errorf("activity: cannot record a %s change to memory %q: %w", c.Tool, c.MemoryID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("activity: cannot record changes: %w", err)
	}
	return nil
}

// ChangesByInvocation returns the changes one run made, in the order they happened,
// ties broken by arrival. An unknown id, and the empty id of a runtime that sent
// none, answer with no rows rather than the whole table.
func (s *Store) ChangesByInvocation(ctx context.Context, id string) ([]Change, error) {
	if id == "" {
		return []Change{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, dreamer, target, invocation_id, tool, memory_id, before, after, reason, at
FROM dream_changes WHERE invocation_id = ? ORDER BY at, id;`, id)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read changes of invocation %q: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	out := []Change{}
	for rows.Next() {
		var (
			c  Change
			at int64
		)
		if err := rows.Scan(&c.ID, &c.Dreamer, &c.Target, &c.InvocationID, &c.Tool, &c.MemoryID,
			&c.Before, &c.After, &c.Reason, &at); err != nil {
			return nil, fmt.Errorf("activity: cannot read changes of invocation %q: %w", id, err)
		}
		c.At = time.Unix(0, at).UTC()
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot read changes of invocation %q: %w", id, err)
	}
	return out, nil
}

// ForgottenSince counts the memories deleted from a target since the given instant,
// whichever dreamer deleted them: the forget cap protects the target's store, so a
// dreamer rebound to the same target inherits what the last one already forgot.
// Only delete_memories counts: a merge removes its absorbed memories too, but it
// keeps their content in the survivor, and the forget cap exists to bound how much
// a dreamer may throw away, not how much it tidies.
func (s *Store) ForgottenSince(ctx context.Context, target string, since time.Time) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM dream_changes WHERE target = ? AND tool = 'delete_memories' AND at >= ?;`,
		target, since.UTC().UnixNano()).Scan(&n); err != nil {
		return 0, fmt.Errorf("activity: cannot count forgotten memories of target %q: %w", target, err)
	}
	return n, nil
}

// Recall is one memory a search handed back: the activity row of the search, whose
// search it was, the memory's id in mem0, the run the search belonged to, where
// the memory sat in the results, and when the search ran. The dreamer reads these
// as history: a memory that agents keep reaching for is protected from being
// forgotten, and what was recalled together guides what to merge or sharpen. A
// memory that was never recalled is not, on its own, a reason to forget it.
type Recall struct {
	// ActivityID is the id of the search's own row in the activity log, zero when
	// the caller has none to point at.
	ActivityID   int64
	Agent        string
	MemoryID     string
	InvocationID string
	Rank         int
	// At is when the search ran. Left zero, RecordRecalls stamps the time it
	// arrived, as Record does.
	At time.Time
}

// RecallStat is how often one memory has been recalled by one agent, and the
// last time it was. Last is nil for a memory never recalled: the same absence
// rule AgentSummary uses for LastUsed, so the caller can tell "never" from a
// count it did not make.
type RecallStat struct {
	MemoryID string
	Count    int
	Last     *time.Time
}

// RecordRecalls appends the memories one search returned, in one transaction, so
// a search that returned five memories is either all five rows or none. A memory
// the same search returned twice is written once, at the rank it first held: the
// recall is of the memory, and a second position in the same list is not a second
// recall.
//
// Like Record, the write runs on the caller's values and not its cancellation,
// and gives up after recordWriteTimeout. The search has already answered its
// agent by the time this runs; a slow or failed recall write must not delay or
// fail that answer, so the caller logs the error and moves on. An empty slice is
// a no-op and touches nothing.
func (s *Store) RecordRecalls(ctx context.Context, rs []Recall) error {
	if len(rs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWriteTimeout)
	defer cancel()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("activity: cannot record recalls: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `INSERT INTO recall (activity_id, agent, memory_id, invocation_id, rank, at) VALUES (?, ?, ?, ?, ?, ?);`

	type pair struct{ agent, memoryID string }
	written := make(map[pair]struct{}, len(rs))
	for _, r := range rs {
		k := pair{r.Agent, r.MemoryID}
		if _, dup := written[k]; dup {
			continue
		}
		written[k] = struct{}{}

		at := r.At
		if at.IsZero() {
			at = time.Now()
		}
		if _, err := tx.ExecContext(ctx, q,
			r.ActivityID, r.Agent, r.MemoryID, r.InvocationID, r.Rank, at.UTC().UnixNano()); err != nil {
			return fmt.Errorf("activity: cannot record a recall of %q for agent %q: %w", r.MemoryID, r.Agent, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("activity: cannot record recalls: %w", err)
	}
	return nil
}

// RecallStats counts how often one agent has recalled each of the named memories
// and when it last did. It answers one entry for every id asked, in the map, so a
// memory with no recalls comes back as zero rather than missing: the dreamer and
// the API both need "never recalled" stated, not inferred from an absence.
func (s *Store) RecallStats(ctx context.Context, agent string, memoryIDs []string) (map[string]RecallStat, error) {
	out := make(map[string]RecallStat, len(memoryIDs))
	if len(memoryIDs) == 0 {
		return out, nil
	}
	for _, id := range memoryIDs {
		out[id] = RecallStat{MemoryID: id}
	}

	q := fmt.Sprintf(`
SELECT memory_id, COUNT(*), MAX(at)
FROM recall
WHERE agent = ? AND memory_id IN (%s)
GROUP BY memory_id;`, strings.TrimSuffix(strings.Repeat("?, ", len(memoryIDs)), ", "))

	args := make([]any, 0, len(memoryIDs)+1)
	args = append(args, agent)
	for _, id := range memoryIDs {
		args = append(args, id)
	}

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read recall stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id     string
			count  int
			lastAt int64
		)
		if err := rows.Scan(&id, &count, &lastAt); err != nil {
			return nil, fmt.Errorf("activity: cannot read recall stats: %w", err)
		}
		last := time.Unix(0, lastAt).UTC()
		out[id] = RecallStat{MemoryID: id, Count: count, Last: &last}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot read recall stats: %w", err)
	}
	return out, nil
}

// RecallsByInvocation returns the recalls one run made, in the order they were
// written: by time, then by row, so a search's memories come back in the rank
// they were handed out. Each recall carries the search's activity row, the agent, memory, invocation, rank,
// and time it was written with. An unknown id answers with no rows, and so does
// the empty id of a runtime that sent none: the answer is never the whole table.
func (s *Store) RecallsByInvocation(ctx context.Context, id string) ([]Recall, error) {
	if id == "" {
		return []Recall{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT activity_id, agent, memory_id, invocation_id, rank, at FROM recall WHERE invocation_id = ? ORDER BY at, id;`, id)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read recalls of invocation %q: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	out := []Recall{}
	for rows.Next() {
		var (
			r  Recall
			at int64
		)
		if err := rows.Scan(&r.ActivityID, &r.Agent, &r.MemoryID, &r.InvocationID, &r.Rank, &at); err != nil {
			return nil, fmt.Errorf("activity: cannot read recalls of invocation %q: %w", id, err)
		}
		r.At = time.Unix(0, at).UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot read recalls of invocation %q: %w", id, err)
	}
	return out, nil
}

// RecallTrackingSince is when recall tracking began for this plugin: the moment
// the recall schema was first created. Recalls before it were never recorded, so
// a memory with zero recalls means "not recalled since then" and not "never
// recalled", and the caller needs this instant to say which. It is stamped once,
// by the schema's INSERT OR IGNORE, and never overwritten: restarts and upgrades
// must not move the start forward and make the earlier silence look like use.
// The stamp has one-second precision: it is taken from strftime('%s'), so two
// instants within the same second are indistinguishable here.
func (s *Store) RecallTrackingSince(ctx context.Context) (time.Time, error) {
	var v string
	if err := s.db.QueryRowContext(ctx,
		`SELECT value FROM meta WHERE key = 'recall_tracking_since';`).Scan(&v); err != nil {
		return time.Time{}, fmt.Errorf("activity: cannot read recall tracking start: %w", err)
	}
	ns, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("activity: recall tracking start %q is not a timestamp: %w", v, err)
	}
	return time.Unix(0, ns).UTC(), nil
}

// countRetention is how long a memory-count snapshot is kept: the metrics window tops
// out at 90 days, so nothing older is ever read.
const countRetention = 90 * 24 * time.Hour

// CountPoint is one snapshot of an agent's memory store: how many memories it held at At,
// and how many of those had been recalled in the 30 days before.
type CountPoint struct {
	At         time.Time
	N          int
	Recalled30 int
}

// RecordMemoryCount stores one snapshot of an agent's memory count. The write bounds
// and detachment are those of Record. Retention is PruneMemoryCounts's job, run once per
// pass rather than per insert.
func (s *Store) RecordMemoryCount(ctx context.Context, agent string, at time.Time, n, recalled30 int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordWriteTimeout)
	defer cancel()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_counts (agent, at, n, recalled30) VALUES (?, ?, ?, ?);`,
		agent, at.UTC().UnixNano(), n, recalled30); err != nil {
		return fmt.Errorf("activity: cannot record memory count of agent %q: %w", agent, err)
	}
	return nil
}

// PruneMemoryCounts deletes the snapshots older than 90 days before now.
func (s *Store) PruneMemoryCounts(ctx context.Context, now time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_counts WHERE at < ?;`,
		now.Add(-countRetention).UTC().UnixNano()); err != nil {
		return fmt.Errorf("activity: cannot prune memory counts: %w", err)
	}
	return nil
}

// LatestCountTimes is when each agent was last snapshotted, one query for all agents.
func (s *Store) LatestCountTimes(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, MAX(at) FROM memory_counts GROUP BY agent;`)
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read latest memory counts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			agent string
			at    int64
		)
		if err := rows.Scan(&agent, &at); err != nil {
			return nil, fmt.Errorf("activity: cannot read latest memory counts: %w", err)
		}
		out[agent] = time.Unix(0, at).UTC()
	}
	return out, rows.Err()
}

// MemoryCountEnds returns an agent's first and last snapshot at or after since; both nil
// when there is none, the same point twice-over (equal values) when there is one.
func (s *Store) MemoryCountEnds(ctx context.Context, agent string, since time.Time) (first, last *CountPoint, err error) {
	one := func(order string) (*CountPoint, error) {
		var (
			p  CountPoint
			at int64
		)
		err := s.db.QueryRowContext(ctx,
			`SELECT at, n, recalled30 FROM memory_counts WHERE agent = ? AND at >= ? ORDER BY at `+order+` LIMIT 1;`,
			agent, since.UTC().UnixNano()).Scan(&at, &p.N, &p.Recalled30)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("activity: cannot read memory counts of agent %q: %w", agent, err)
		}
		p.At = time.Unix(0, at).UTC()
		return &p, nil
	}
	if first, err = one("ASC"); err != nil || first == nil {
		return nil, nil, err
	}
	last, err = one("DESC")
	return first, last, err
}

// RecalledSince counts how many of the named memories agent has a recall of at or after
// since.
func (s *Store) RecalledSince(ctx context.Context, agent string, memoryIDs []string, since time.Time) (int, error) {
	if len(memoryIDs) == 0 {
		return 0, nil
	}
	q := fmt.Sprintf(`SELECT COUNT(DISTINCT memory_id) FROM recall WHERE agent = ? AND at >= ? AND memory_id IN (%s);`,
		strings.TrimSuffix(strings.Repeat("?, ", len(memoryIDs)), ", "))
	args := make([]any, 0, len(memoryIDs)+2)
	args = append(args, agent, since.UTC().UnixNano())
	for _, id := range memoryIDs {
		args = append(args, id)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("activity: cannot count recalled memories of agent %q: %w", agent, err)
	}
	return n, nil
}

// MemoryCounts returns an agent's snapshots taken at or after since, oldest first.
func (s *Store) MemoryCounts(ctx context.Context, agent string, since time.Time) ([]CountPoint, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT at, n, recalled30 FROM memory_counts WHERE agent = ? AND at >= ? ORDER BY at;`,
		agent, since.UTC().UnixNano())
	if err != nil {
		return nil, fmt.Errorf("activity: cannot read memory counts of agent %q: %w", agent, err)
	}
	defer func() { _ = rows.Close() }()
	out := []CountPoint{}
	for rows.Next() {
		var (
			p  CountPoint
			at int64
		)
		if err := rows.Scan(&at, &p.N, &p.Recalled30); err != nil {
			return nil, fmt.Errorf("activity: cannot read memory counts of agent %q: %w", agent, err)
		}
		p.At = time.Unix(0, at).UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot read memory counts of agent %q: %w", agent, err)
	}
	return out, nil
}

// ChangeCount is how many changes of one tool a target had on one UTC day.
type ChangeCount struct {
	Day    string // YYYY-MM-DD, UTC
	Target string
	Tool   string
	N      int
}

// ChangeCounts counts the dream changes made at or after since, per UTC day, target and
// tool, for the three dream tools. A merge is counted by the memories it merged away:
// merge_memories also writes a row for the survivor's rewrite (non-empty After), which
// is not a memory lost, so only rows with an empty After are counted.
func (s *Store) ChangeCounts(ctx context.Context, since time.Time) ([]ChangeCount, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT strftime('%Y-%m-%d', at / 1000000000, 'unixepoch') AS day, target, tool, COUNT(*)
FROM dream_changes
WHERE at >= ?
  AND (tool IN ('update_memory', 'delete_memories') OR (tool = 'merge_memories' AND after = ''))
GROUP BY day, target, tool
ORDER BY day, target, tool;`, since.UTC().UnixNano())
	if err != nil {
		return nil, fmt.Errorf("activity: cannot count changes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []ChangeCount{}
	for rows.Next() {
		var c ChangeCount
		if err := rows.Scan(&c.Day, &c.Target, &c.Tool, &c.N); err != nil {
			return nil, fmt.Errorf("activity: cannot count changes: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("activity: cannot count changes: %w", err)
	}
	return out, nil
}
