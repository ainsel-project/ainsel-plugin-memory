// Package dream keeps which agent each dreamer dreams for. A dreamer is an agent
// bound to exactly one target agent; the plugin resolves a dream tool call's target
// from the caller's agent id through this store, every call, never from a cache.
package dream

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

// Store keeps the dream bindings table on the same SQLite file as the activity log
// and the install table. One file because one volume: the chart mounts a single PVC
// at DATA_DIR, and this plugin's own state belongs in one place to back up and reclaim.
//
// Like the setup store it opens the file as its own handle, capped at one connection,
// with the same busy_timeout, so a write that finds the file locked waits rather than
// fails. Bindings change rarely (a wizard apply, a loop pass), so the wait is never
// on the path of a dream tool call's read.
type Store struct {
	db *sql.DB
}

// Binding is one dreamer's row. Dreamer and Target are agent resource ids. ImageID,
// TriggerID, LastReconcile and Drift are filled only by the wizard and the loop; they
// sit in the schema now so that later work needs no migration.
type Binding struct {
	Dreamer       string
	Target        string
	GroupID       string
	ImageID       string
	TriggerID     string
	CreatedAt     time.Time
	LastReconcile *time.Time
	Drift         string
	// KeyVersion is the settings key version the dreamer's credential was written
	// with; LLM is the provider|model|url fingerprint it was created with. Both let
	// the loop see a dreamer that no longer matches the settings.
	KeyVersion int
	LLM        string
}

// bindingsSchema is the dream bindings table. `target UNIQUE` is the rule "one dreamer
// per target" written in the database rather than in a check that could be skipped:
// a second dreamer for the same target is refused by the engine. The timestamp columns are UTC
// nanoseconds like the rest of the plugin; last_reconcile is nullable because "the
// loop has never seen this binding" is not the same fact as a moment.
const bindingsSchema = `
CREATE TABLE IF NOT EXISTS dream_bindings (
	dreamer        TEXT    PRIMARY KEY,
	target         TEXT    NOT NULL UNIQUE,
	group_id       TEXT    NOT NULL,
	image_id       TEXT    NOT NULL DEFAULT '',
	trigger_id     TEXT    NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL,
	last_reconcile INTEGER,
	drift          TEXT    NOT NULL DEFAULT ''
);`

// bindingsAddedColumns are columns added after the first schema shipped. CREATE TABLE IF
// NOT EXISTS leaves an older table as it was, so OpenStore adds each one that is missing.
var bindingsAddedColumns = []struct{ name, def string }{
	{"key_version", "INTEGER NOT NULL DEFAULT 0"},
	{"llm", "TEXT NOT NULL DEFAULT ''"},
}

// addMissingColumns adds each of bindingsAddedColumns the table lacks, found by PRAGMA table_info.
func addMissingColumns(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(dream_bindings)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, c := range bindingsAddedColumns {
		if have[c.name] {
			continue
		}
		if _, err := db.ExecContext(ctx, `ALTER TABLE dream_bindings ADD COLUMN `+c.name+` `+c.def); err != nil {
			return err
		}
	}
	return nil
}

// OpenStore opens the bindings table in dir, the same directory and the same file as
// the activity log. An empty dir is a refusal, not a default: a table written to the
// container's read-only root fails at the first write, far from the reason it was asked for.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("dream: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("dream: cannot create dir %q: %w", dir, err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("dream: cannot open database in %q: %w", dir, err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(context.Background(), bindingsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("dream: cannot create schema in %q: %w", dir, err)
	}
	if err := addMissingColumns(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("dream: cannot migrate schema in %q: %w", dir, err)
	}
	return &Store{db: db}, nil
}

// Close releases the database handle.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("dream: cannot close database: %w", err)
	}
	return nil
}

// Bind writes the dreamer's binding, creating or replacing the row for that dreamer.
// Binding a second dreamer to a target that already has one fails at the UNIQUE
// constraint, and that error is the answer, not a case to paper over.
func (s *Store) Bind(ctx context.Context, b Binding) error {
	if b.Dreamer == "" || b.Target == "" {
		return errors.New("dream: a binding needs a dreamer and a target")
	}
	if b.Dreamer == b.Target {
		return errors.New("dream: an agent cannot dream for itself")
	}
	if b.GroupID == "" {
		return errors.New("dream: a binding needs a group id")
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = time.Now()
	}
	var lastReconcile any
	if b.LastReconcile != nil {
		lastReconcile = b.LastReconcile.UTC().UnixNano()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO dream_bindings (dreamer, target, group_id, image_id, trigger_id, created_at, last_reconcile, drift, key_version, llm)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(dreamer) DO UPDATE SET
	target = excluded.target,
	group_id = excluded.group_id,
	image_id = excluded.image_id,
	trigger_id = excluded.trigger_id,
	created_at = excluded.created_at,
	last_reconcile = excluded.last_reconcile,
	drift = excluded.drift,
	key_version = excluded.key_version,
	llm = excluded.llm`,
		b.Dreamer, b.Target, b.GroupID, b.ImageID, b.TriggerID,
		b.CreatedAt.UTC().UnixNano(), lastReconcile, b.Drift, b.KeyVersion, b.LLM)
	if err != nil {
		return fmt.Errorf("dream: cannot bind %s to %s: %w", b.Dreamer, b.Target, err)
	}
	return nil
}

// DisablingDrift marks a binding whose teardown has begun. TargetOf answers "not a
// dreamer" for such a row, so the dream tools refuse from the moment it is set;
// DreamerOf and All still return it, so a teardown can resume.
const DisablingDrift = "disabling"

// SetStatus records when the loop last reconciled a dreamer and what drift it found.
// A dreamer with no binding is refused: the loop only walks bindings it has, so a
// status for a missing one means the caller is out of step with the table.
//
// A row marked DisablingDrift is never overwritten by another status: the mark is what
// keeps the dream tools refusing and what tells a resumed teardown where it stands, so
// only a write of DisablingDrift itself touches such a row. The skipped write is a
// quiet no-op, not an error — the caller lost a race it was meant to lose.
func (s *Store) SetStatus(ctx context.Context, dreamer string, at time.Time, drift string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE dream_bindings SET last_reconcile = ?, drift = ?
		 WHERE dreamer = ? AND (drift != ? OR ? = ?)`,
		at.UTC().UnixNano(), drift, dreamer, DisablingDrift, drift, DisablingDrift)
	if err != nil {
		return fmt.Errorf("dream: cannot set status for %s: %w", dreamer, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dream: cannot confirm status for %s: %w", dreamer, err)
	}
	if n == 0 {
		return s.requireBinding(ctx, dreamer)
	}
	return nil
}

// SetLLM records the key version and LLM fingerprint a dreamer's credential and agent
// were written with, leaving every other field alone. A dreamer with no binding is refused.
func (s *Store) SetLLM(ctx context.Context, dreamer string, keyVersion int, llm string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE dream_bindings SET key_version = ?, llm = ? WHERE dreamer = ?`, keyVersion, llm, dreamer)
	if err != nil {
		return fmt.Errorf("dream: cannot set llm for %s: %w", dreamer, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dream: cannot confirm llm for %s: %w", dreamer, err)
	}
	if n == 0 {
		return fmt.Errorf("dream: no binding for dreamer %s", dreamer)
	}
	return nil
}

// ErrDisabling is what SetTrigger answers for a row marked disabling: the write was skipped.
var ErrDisabling = errors.New("dream: binding is being disabled")

// SetTrigger replaces the dreamer's cron trigger id after the loop re-created the
// trigger, leaving every other field alone. Like SetStatus it skips a row marked
// disabling, and refuses a dreamer with no binding.
func (s *Store) SetTrigger(ctx context.Context, dreamer, triggerID string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE dream_bindings SET trigger_id = ? WHERE dreamer = ? AND drift != ?`,
		triggerID, dreamer, DisablingDrift)
	if err != nil {
		return fmt.Errorf("dream: cannot set trigger for %s: %w", dreamer, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dream: cannot confirm trigger for %s: %w", dreamer, err)
	}
	if n == 0 {
		if err := s.requireBinding(ctx, dreamer); err != nil {
			return err
		}
		return ErrDisabling
	}
	return nil
}

// ClearTrigger blanks the dreamer's trigger id once a teardown has deleted the trigger
// (or confirmed it gone). Unlike SetTrigger it is meant for a row marked disabling: it is
// how a teardown records its own progress, so a resumed teardown does not ask the hub to
// delete a trigger that is already gone — a request the hub answers with a 403, not a
// 404, once the trigger's ownership row went with it. A dreamer with no binding is refused.
func (s *Store) ClearTrigger(ctx context.Context, dreamer string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE dream_bindings SET trigger_id = '' WHERE dreamer = ?`, dreamer)
	if err != nil {
		return fmt.Errorf("dream: cannot clear trigger for %s: %w", dreamer, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("dream: cannot confirm trigger clear for %s: %w", dreamer, err)
	}
	if n == 0 {
		return fmt.Errorf("dream: no binding for dreamer %s", dreamer)
	}
	return nil
}

// requireBinding answers an update that touched no row: an error when the dreamer has
// no binding at all, nil when the row exists and the guard skipped it.
func (s *Store) requireBinding(ctx context.Context, dreamer string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM dream_bindings WHERE dreamer = ?`, dreamer).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("dream: no binding for dreamer %s", dreamer)
	}
	if err != nil {
		return fmt.Errorf("dream: cannot confirm binding for %s: %w", dreamer, err)
	}
	return nil
}

// TargetOf returns the target the dreamer is bound to. The bool is false when the
// agent is not a dreamer, which is an answer the caller branches on, not an error.
func (s *Store) TargetOf(ctx context.Context, dreamer string) (string, bool, error) {
	var target string
	err := s.db.QueryRowContext(ctx,
		`SELECT target FROM dream_bindings WHERE dreamer = ? AND drift != ?`, dreamer, DisablingDrift).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("dream: cannot read target of %s: %w", dreamer, err)
	}
	return target, true, nil
}

// IsDreamer reports whether the agent has any binding as a dreamer, a binding whose
// teardown has begun (DisablingDrift) included. Unlike TargetOf it is the question "must
// this agent be kept off its own memory tools", which a half-finished turn-off does not end.
func (s *Store) IsDreamer(ctx context.Context, agentID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM dream_bindings WHERE dreamer = ?`, agentID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("dream: cannot read whether %s is a dreamer: %w", agentID, err)
	}
	return true, nil
}

// DreamerOf returns the dreamer bound to the target. The bool is false when no dreamer
// dreams for that target.
func (s *Store) DreamerOf(ctx context.Context, target string) (string, bool, error) {
	var dreamer string
	err := s.db.QueryRowContext(ctx,
		`SELECT dreamer FROM dream_bindings WHERE target = ?`, target).Scan(&dreamer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("dream: cannot read dreamer of %s: %w", target, err)
	}
	return dreamer, true, nil
}

// Unbind removes the dreamer's binding. A binding already gone is not an error.
func (s *Store) Unbind(ctx context.Context, dreamer string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM dream_bindings WHERE dreamer = ?`, dreamer); err != nil {
		return fmt.Errorf("dream: cannot unbind %s: %w", dreamer, err)
	}
	return nil
}

// All reads every binding, oldest first, so the order is stable across passes of the loop.
func (s *Store) All(ctx context.Context) ([]Binding, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT dreamer, target, group_id, image_id, trigger_id, created_at, last_reconcile, drift, key_version, llm
FROM dream_bindings ORDER BY created_at, dreamer`)
	if err != nil {
		return nil, fmt.Errorf("dream: cannot list bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Binding
	for rows.Next() {
		var (
			b             Binding
			createdAt     int64
			lastReconcile *int64
		)
		if err := rows.Scan(&b.Dreamer, &b.Target, &b.GroupID, &b.ImageID, &b.TriggerID,
			&createdAt, &lastReconcile, &b.Drift, &b.KeyVersion, &b.LLM); err != nil {
			return nil, fmt.Errorf("dream: cannot read binding row: %w", err)
		}
		b.CreatedAt = time.Unix(0, createdAt).UTC()
		if lastReconcile != nil {
			t := time.Unix(0, *lastReconcile).UTC()
			b.LastReconcile = &t
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dream: cannot read bindings: %w", err)
	}
	return out, nil
}
