// Package dreamqueue runs dreams one at a time. Every dreamer's cron trigger is kept
// disabled; the driver here enables one for a single minute, waits for the hub
// invocation it causes to end, and only then starts the next dreamer in the queue.
package dreamqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// The pure-Go SQLite driver; the plugin image is distroless with CGO off.
	_ "modernc.org/sqlite"
)

// Run outcomes. An empty outcome is a run still starting or dreaming.
const (
	OutcomeDone          = "done"
	OutcomeFailed        = "failed"
	OutcomeTimedOut      = "timed-out"
	OutcomeFailedToStart = "failed-to-start"
	OutcomeCancelled     = "cancelled"
)

// Round reasons.
const (
	ReasonSchedule = "schedule"
	ReasonRunNow   = "run-now"
)

// Store keeps the queue, the runs and the rounds on the same SQLite file as the other
// stores, as its own handle capped at one connection with the same busy_timeout.
type Store struct {
	db            *sql.DB
	statusChanges statusChanges
}

// Run is one dream: the driver enabled Dreamer's trigger at RequestedAt on behalf of
// Target. InvocationID, EventID (the hub event behind it) and StartedAt are set once
// the hub invocation is seen; EndedAt
// and Outcome once it ended or the driver gave up on it. TriggerEnabled is whether the
// driver still owes the hub a disable for this run's trigger. RoundID is 0 for a run
// that belongs to no round.
type Run struct {
	ID             int64      `json:"id"`
	RoundID        int64      `json:"roundId"`
	Target         string     `json:"target"`
	Dreamer        string     `json:"dreamer"`
	TriggerID      string     `json:"triggerId"`
	RequestedAt    time.Time  `json:"requestedAt"`
	InvocationID   string     `json:"invocationId"`
	EventID        string     `json:"eventId"`
	StartedAt      *time.Time `json:"startedAt"`
	EndedAt        *time.Time `json:"endedAt"`
	Outcome        string     `json:"outcome"`
	TriggerEnabled bool       `json:"triggerEnabled"`
	// LookupOKAt is the last time a successful look for the run's invocation found
	// none; nil when every look so far failed. It tells a run that did not start from
	// one whose start the hub could not show.
	LookupOKAt *time.Time `json:"-"`
}

// DurationSeconds is how long the run dreamed, from its invocation's start to its end,
// in whole seconds; nil while it is still running or when it never started.
func (r Run) DurationSeconds() *int64 {
	if r.StartedAt == nil || r.EndedAt == nil {
		return nil
	}
	d := int64(r.EndedAt.Sub(*r.StartedAt) / time.Second)
	return &d
}

// entry is one queued target. Pos orders the queue (lowest first); it is REAL so a
// target can be put in front of the head without renumbering the rest.
type entry struct {
	Target     string
	Pos        float64
	RoundID    int64
	EnqueuedAt time.Time
}

const queueSchema = `
CREATE TABLE IF NOT EXISTS dream_queue (
	target      TEXT    PRIMARY KEY,
	pos         REAL    NOT NULL,
	round_id    INTEGER NOT NULL,
	enqueued_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS dream_runs (
	id              INTEGER PRIMARY KEY,
	round_id        INTEGER,
	target          TEXT    NOT NULL,
	dreamer         TEXT    NOT NULL,
	trigger_id      TEXT    NOT NULL,
	requested_at    INTEGER NOT NULL,
	invocation_id   TEXT    NOT NULL DEFAULT '',
	started_at      INTEGER,
	ended_at        INTEGER,
	outcome         TEXT    NOT NULL DEFAULT '',
	trigger_enabled INTEGER NOT NULL DEFAULT 0,
	event_id        TEXT    NOT NULL DEFAULT '',
	lookup_ok_at    INTEGER
);
CREATE TABLE IF NOT EXISTS dream_rounds (
	id         INTEGER PRIMARY KEY,
	started_at INTEGER NOT NULL,
	reason     TEXT    NOT NULL
);`

// OpenStore opens the queue tables in dir, the same directory and file as the other
// stores. An empty dir is a refusal, not a default.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("dreamqueue: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot create dir %q: %w", dir, err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot open database in %q: %w", dir, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), queueSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("dreamqueue: cannot create schema in %q: %w", dir, err)
	}
	if err := addRunColumns(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("dreamqueue: cannot add run columns in %q: %w", dir, err)
	}
	return &Store{db: db}, nil
}

// runAddedColumns are the dream_runs columns added after the table first shipped.
var runAddedColumns = []struct{ name, def string }{
	{"event_id", "TEXT NOT NULL DEFAULT ''"},
	{"lookup_ok_at", "INTEGER"},
}

// addRunColumns adds each of runAddedColumns a table created before it existed lacks.
func addRunColumns(ctx context.Context, db *sql.DB) error {
	for _, c := range runAddedColumns {
		var n int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pragma_table_info('dream_runs') WHERE name = ?`, c.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, `ALTER TABLE dream_runs ADD COLUMN `+c.name+` `+c.def); err != nil {
			return err
		}
	}
	return nil
}

// Close releases the database handle.
func (q *Store) Close() error {
	if err := q.db.Close(); err != nil {
		return fmt.Errorf("dreamqueue: cannot close database: %w", err)
	}
	return nil
}

const runColumns = `id, round_id, target, dreamer, trigger_id, requested_at, invocation_id, event_id, started_at, ended_at, outcome, trigger_enabled, lookup_ok_at`

func nanos(t time.Time) int64 { return t.UTC().UnixNano() }

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

func optTime(n *int64) *time.Time {
	if n == nil {
		return nil
	}
	t := fromNanos(*n)
	return &t
}

type scanner interface{ Scan(dest ...any) error }

func scanRun(s scanner) (Run, error) {
	var (
		r              Run
		roundID        *int64
		requested      int64
		started, ended *int64
		lookupOK       *int64
		triggerEnabled int
	)
	if err := s.Scan(&r.ID, &roundID, &r.Target, &r.Dreamer, &r.TriggerID, &requested,
		&r.InvocationID, &r.EventID, &started, &ended, &r.Outcome, &triggerEnabled, &lookupOK); err != nil {
		return Run{}, err
	}
	if roundID != nil {
		r.RoundID = *roundID
	}
	r.RequestedAt = fromNanos(requested)
	r.StartedAt, r.EndedAt, r.LookupOKAt = optTime(started), optTime(ended), optTime(lookupOK)
	r.TriggerEnabled = triggerEnabled != 0
	return r, nil
}

func (q *Store) queryRuns(ctx context.Context, where string, args ...any) ([]Run, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT `+runColumns+` FROM dream_runs `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot read runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("dreamqueue: cannot read run row: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot read runs: %w", err)
	}
	return out, nil
}

// Runs lists every run requested at or after since, oldest first.
func (q *Store) Runs(ctx context.Context, since time.Time) ([]Run, error) {
	return q.queryRuns(ctx, `WHERE requested_at >= ? ORDER BY requested_at, id`, nanos(since))
}

// currentRun is the run still starting or dreaming, if any. There is at most one by
// construction; should there be more, the newest is the one being watched.
func (q *Store) currentRun(ctx context.Context) (*Run, error) {
	runs, err := q.queryRuns(ctx, `WHERE outcome = '' ORDER BY id DESC LIMIT 1`)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

// owedDisables are runs whose trigger is still enabled although the run no longer
// needs it: the invocation was seen, or the run already has an outcome.
func (q *Store) owedDisables(ctx context.Context) ([]Run, error) {
	return q.queryRuns(ctx, `WHERE trigger_enabled = 1 AND (invocation_id != '' OR outcome != '') ORDER BY id`)
}

// lastFinished is each target's newest run with an outcome.
func (q *Store) lastFinished(ctx context.Context) (map[string]Run, error) {
	runs, err := q.queryRuns(ctx, `WHERE outcome != '' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	out := map[string]Run{}
	for _, r := range runs {
		out[r.Target] = r
	}
	return out, nil
}

// lastDone is when each target's newest completed (done) dream ended.
func (q *Store) lastDone(ctx context.Context) (map[string]time.Time, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT target, MAX(COALESCE(ended_at, requested_at)) FROM dream_runs WHERE outcome = ? GROUP BY target`, OutcomeDone)
	if err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot read last dreams: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]time.Time{}
	for rows.Next() {
		var (
			target string
			at     int64
		)
		if err := rows.Scan(&target, &at); err != nil {
			return nil, fmt.Errorf("dreamqueue: cannot read last dream row: %w", err)
		}
		out[target] = fromNanos(at)
	}
	return out, rows.Err()
}

// invocationUsed reports whether a run already claimed the invocation, so a dreamer
// dreamed twice in a row does not hand its earlier invocation to the later run.
func (q *Store) invocationUsed(ctx context.Context, invocationID string) (bool, error) {
	var one int
	err := q.db.QueryRowContext(ctx, `SELECT 1 FROM dream_runs WHERE invocation_id = ? LIMIT 1`, invocationID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("dreamqueue: cannot read invocation %s: %w", invocationID, err)
	}
	return true, nil
}

// startRun records a run with its trigger enabled and takes its target off the queue,
// in one transaction.
func (q *Store) startRun(ctx context.Context, r Run) (int64, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot begin run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var roundID any
	if r.RoundID != 0 {
		roundID = r.RoundID
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO dream_runs (round_id, target, dreamer, trigger_id, requested_at, trigger_enabled) VALUES (?, ?, ?, ?, ?, 1)`,
		roundID, r.Target, r.Dreamer, r.TriggerID, nanos(r.RequestedAt))
	if err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot record run for %s: %w", r.Target, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot read run id for %s: %w", r.Target, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM dream_queue WHERE target = ?`, r.Target); err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot dequeue %s: %w", r.Target, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot commit run for %s: %w", r.Target, err)
	}
	q.statusChanges.publish()
	return id, nil
}

// statusChanged publishes only after a successful status-affecting write.
func (q *Store) statusChanged(err error) error {
	if err == nil {
		q.statusChanges.publish()
	}
	return err
}

func (q *Store) exec(ctx context.Context, what, query string, args ...any) error {
	if _, err := q.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("dreamqueue: cannot %s: %w", what, err)
	}
	return nil
}

func (q *Store) setInvocation(ctx context.Context, runID int64, invocationID, eventID string, startedAt time.Time) error {
	return q.statusChanged(q.exec(ctx, "record invocation", `UPDATE dream_runs SET invocation_id = ?, event_id = ?, started_at = ? WHERE id = ?`,
		invocationID, eventID, nanos(startedAt), runID))
}

// setLookupOK records a successful look for the run's invocation that found none.
func (q *Store) setLookupOK(ctx context.Context, runID int64, at time.Time) error {
	return q.exec(ctx, "record invocation lookup", `UPDATE dream_runs SET lookup_ok_at = ? WHERE id = ?`, nanos(at), runID)
}

func (q *Store) clearTriggerEnabled(ctx context.Context, runID int64) error {
	return q.exec(ctx, "record trigger disable", `UPDATE dream_runs SET trigger_enabled = 0 WHERE id = ?`, runID)
}

func (q *Store) finish(ctx context.Context, runID int64, outcome string, endedAt time.Time) error {
	return q.statusChanged(q.exec(ctx, "record outcome", `UPDATE dream_runs SET outcome = ?, ended_at = ? WHERE id = ?`,
		outcome, nanos(endedAt), runID))
}

// queue lists the queued targets, head first.
func (q *Store) queue(ctx context.Context) ([]entry, error) {
	rows, err := q.db.QueryContext(ctx, `SELECT target, pos, round_id, enqueued_at FROM dream_queue ORDER BY pos, target`)
	if err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot read queue: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []entry
	for rows.Next() {
		var (
			e  entry
			at int64
		)
		if err := rows.Scan(&e.Target, &e.Pos, &e.RoundID, &at); err != nil {
			return nil, fmt.Errorf("dreamqueue: cannot read queue row: %w", err)
		}
		e.EnqueuedAt = fromNanos(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// enqueue appends targets to the tail of the queue in the order given. A target
// already queued keeps its place.
func (q *Store) enqueue(ctx context.Context, targets []string, roundID int64, at time.Time) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("dreamqueue: cannot begin enqueue: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var tail float64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(pos), 0) FROM dream_queue`).Scan(&tail); err != nil {
		return fmt.Errorf("dreamqueue: cannot read queue tail: %w", err)
	}
	for _, t := range targets {
		tail++
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO dream_queue (target, pos, round_id, enqueued_at) VALUES (?, ?, ?, ?) ON CONFLICT(target) DO NOTHING`,
			t, tail, roundID, nanos(at)); err != nil {
			return fmt.Errorf("dreamqueue: cannot enqueue %s: %w", t, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("dreamqueue: cannot commit enqueue: %w", err)
	}
	if len(targets) > 0 {
		q.statusChanges.publish()
	}
	return nil
}

// putFirst moves the target to the head of the queue, enqueuing it under roundID when
// it is not queued yet.
func (q *Store) putFirst(ctx context.Context, target string, roundID int64, at time.Time) error {
	return q.statusChanged(q.exec(ctx, "put "+target+" first", `
INSERT INTO dream_queue (target, pos, round_id, enqueued_at)
VALUES (?, (SELECT COALESCE(MIN(pos), 1) - 1 FROM dream_queue), ?, ?)
ON CONFLICT(target) DO UPDATE SET pos = (SELECT COALESCE(MIN(pos), 1) - 1 FROM dream_queue)`,
		target, roundID, nanos(at)))
}

// clearQueue empties the queue.
func (q *Store) clearQueue(ctx context.Context) error {
	return q.statusChanged(q.exec(ctx, "clear the queue", `DELETE FROM dream_queue`))
}

func (q *Store) dequeue(ctx context.Context, target string) error {
	return q.statusChanged(q.exec(ctx, "dequeue "+target, `DELETE FROM dream_queue WHERE target = ?`, target))
}

func (q *Store) addRound(ctx context.Context, startedAt time.Time, reason string) (int64, error) {
	res, err := q.db.ExecContext(ctx, `INSERT INTO dream_rounds (started_at, reason) VALUES (?, ?)`, nanos(startedAt), reason)
	if err != nil {
		return 0, fmt.Errorf("dreamqueue: cannot record round: %w", err)
	}
	q.statusChanges.publish()
	return res.LastInsertId()
}

// lastScheduledRoundStart is when the newest scheduled round started; zero when none did.
func (q *Store) lastScheduledRoundStart(ctx context.Context) (time.Time, error) {
	var at *int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT MAX(started_at) FROM dream_rounds WHERE reason = ?`, ReasonSchedule).Scan(&at); err != nil {
		return time.Time{}, fmt.Errorf("dreamqueue: cannot read last round: %w", err)
	}
	if at == nil {
		return time.Time{}, nil
	}
	return fromNanos(*at), nil
}

// roundTargets are the targets that have a run in the round.
func (q *Store) roundTargets(ctx context.Context, roundID int64) (map[string]bool, error) {
	runs, err := q.queryRuns(ctx, `WHERE round_id = ?`, roundID)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range runs {
		out[r.Target] = true
	}
	return out, nil
}

// RoundProgress is the round being worked down: when it started, how many of its
// targets have a finished run and how many it has in all (finished, running and queued).
type RoundProgress struct {
	ID        int64     `json:"id"`
	StartedAt time.Time `json:"startedAt"`
	Done      int       `json:"done"`
	Total     int       `json:"total"`
}

// CurrentRound is the round that still has a target queued or running; nil when none does.
func (q *Store) CurrentRound(ctx context.Context) (*RoundProgress, error) {
	cur, err := q.currentRun(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := q.queue(ctx)
	if err != nil {
		return nil, err
	}
	id := activeRound(cur, entries)
	if id == 0 {
		return nil, nil
	}
	var started int64
	if err := q.db.QueryRowContext(ctx, `SELECT started_at FROM dream_rounds WHERE id = ?`, id).Scan(&started); err != nil {
		return nil, fmt.Errorf("dreamqueue: cannot read round %d: %w", id, err)
	}
	runs, err := q.queryRuns(ctx, `WHERE round_id = ?`, id)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	finished := map[string]bool{}
	for _, r := range runs {
		seen[r.Target] = true
		if r.Outcome != "" {
			finished[r.Target] = true
		}
	}
	done := len(finished)
	total := len(seen)
	for _, e := range entries {
		if e.RoundID == id && !seen[e.Target] {
			total++
		}
	}
	return &RoundProgress{ID: id, StartedAt: fromNanos(started), Done: done, Total: total}, nil
}
