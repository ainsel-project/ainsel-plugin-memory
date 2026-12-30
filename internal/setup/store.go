package setup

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

// Store keeps the install table: one row per agent this plugin has wired, on the
// same SQLite file as the activity log. One file because one volume: the chart
// mounts a single PVC at DATA_DIR, and two databases in it would be two things to
// back up and reclaim for the same purpose — remembering this plugin's own state.
//
// The two stores open the file as separate handles, each capped at one connection,
// with the same busy_timeout: a write that finds the file locked waits rather than
// fails, which is the whole of the cross-handle discipline. Writes here are rare —
// a wizard apply and one small update per loop pass per wired agent — so the wait is
// never on the path of a memory call.
type Store struct {
	db *sql.DB
}

// installsSchema is the install table. `at` columns are UTC nanoseconds like the
// activity log's, so no layout can confuse an ordering; last_reconcile is nullable
// because "the loop has never seen this row" is not the same fact as a moment.
const installsSchema = `
CREATE TABLE IF NOT EXISTS installs (
	agent_id       TEXT    PRIMARY KEY,
	agent_name     TEXT    NOT NULL,
	group_id       TEXT    NOT NULL,
	image_id       TEXT    NOT NULL,
	added_mcp      INTEGER NOT NULL,
	added_skill    INTEGER NOT NULL,
	added_grant    INTEGER NOT NULL DEFAULT 0,
	wired_at       INTEGER NOT NULL,
	last_reconcile INTEGER,
	drift          TEXT    NOT NULL
);`

// OpenStore opens the install table in dir — the same directory the activity log
// lives in, and the same file. An empty dir is a refusal, not a default: a table
// written to the container's read-only root is a table that fails at the first
// write, far from the reason it was asked for.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("setup: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("setup: cannot create dir %q: %w", dir, err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("setup: cannot open database in %q: %w", dir, err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(context.Background(), installsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("setup: cannot create schema in %q: %w", dir, err)
	}
	if err := addGrantColumn(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("setup: cannot migrate schema in %q: %w", dir, err)
	}
	return &Store{db: db}, nil
}

// addGrantColumn gives a table made before the tool grant existed its added_grant
// column. CREATE TABLE IF NOT EXISTS leaves an older table as it was, so the column is
// added here when it is missing; the default 0 is the truth for every older row — no
// version before this one wrote a grant.
func addGrantColumn(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info('installs')`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		has = has || name == "added_grant"
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if has {
		return nil
	}
	_, err = db.ExecContext(ctx, `ALTER TABLE installs ADD COLUMN added_grant INTEGER NOT NULL DEFAULT 0`)
	return err
}

// Close releases the database handle.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("setup: cannot close database: %w", err)
	}
	return nil
}

// Save writes the row, creating or replacing it. The added-flags are the caller's
// to have merged (Apply does that with the row it read first) — Save stores what it
// is handed, because the merge is a rule about the platform's rows, not about this
// table.
func (s *Store) Save(ctx context.Context, in Install) error {
	if in.AgentID == "" {
		return errors.New("setup: install row needs an agent id")
	}
	var lastReconcile any
	if in.LastReconcile != nil {
		lastReconcile = in.LastReconcile.UTC().UnixNano()
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO installs (agent_id, agent_name, group_id, image_id, added_mcp, added_skill, added_grant, wired_at, last_reconcile, drift)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(agent_id) DO UPDATE SET
	agent_name = excluded.agent_name,
	group_id = excluded.group_id,
	image_id = excluded.image_id,
	added_mcp = excluded.added_mcp,
	added_skill = excluded.added_skill,
	added_grant = excluded.added_grant,
	wired_at = excluded.wired_at,
	last_reconcile = excluded.last_reconcile,
	drift = excluded.drift`,
		in.AgentID, in.AgentName, in.GroupID, in.ImageID,
		boolInt(in.AddedMCPServer), boolInt(in.AddedSkill), boolInt(in.AddedGrant),
		in.WiredAt.UTC().UnixNano(), lastReconcile, in.Drift)
	if err != nil {
		return fmt.Errorf("setup: cannot save install for %s: %w", in.AgentID, err)
	}
	return nil
}

// Get reads one row. sql.ErrNoRows comes back as (zero, nil): "no install for this
// agent" is an answer, not a failure, and it is the common case everywhere Get is
// asked.
func (s *Store) Get(ctx context.Context, agentID string) (Install, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT agent_id, agent_name, group_id, image_id, added_mcp, added_skill, added_grant, wired_at, last_reconcile, drift
FROM installs WHERE agent_id = ?`, agentID)
	in, err := scanInstall(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Install{}, nil
	}
	return in, err
}

// List reads every row, oldest wiring first — the order a table of installs reads
// best in, and stable across passes of the loop.
func (s *Store) List(ctx context.Context) ([]Install, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT agent_id, agent_name, group_id, image_id, added_mcp, added_skill, added_grant, wired_at, last_reconcile, drift
FROM installs ORDER BY wired_at, agent_id`)
	if err != nil {
		return nil, fmt.Errorf("setup: cannot list installs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Install
	for rows.Next() {
		in, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("setup: cannot read installs: %w", err)
	}
	return out, nil
}

// Delete drops one row. Removing the row is separate from reverting the image: the
// caller reverts first and deletes after, so a failed revert leaves the row — and
// the memory of what still has to be taken back.
func (s *Store) Delete(ctx context.Context, agentID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM installs WHERE agent_id = ?`, agentID); err != nil {
		return fmt.Errorf("setup: cannot delete install for %s: %w", agentID, err)
	}
	return nil
}

// scanner is the shape both Get and List hand a row through — database/sql's
// interface for "scan these columns into destinations".
type scanner interface {
	Scan(dest ...any) error
}

func scanInstall(row scanner) (Install, error) {
	var (
		in            Install
		addedMCP      int
		addedSkill    int
		addedGrant    int
		wiredAt       int64
		lastReconcile *int64
	)
	err := row.Scan(&in.AgentID, &in.AgentName, &in.GroupID, &in.ImageID,
		&addedMCP, &addedSkill, &addedGrant, &wiredAt, &lastReconcile, &in.Drift)
	if err != nil {
		return Install{}, fmt.Errorf("setup: cannot read install row: %w", err)
	}
	in.AddedMCPServer, in.AddedSkill, in.AddedGrant = addedMCP != 0, addedSkill != 0, addedGrant != 0
	in.WiredAt = time.Unix(0, wiredAt).UTC()
	if lastReconcile != nil {
		t := time.Unix(0, *lastReconcile).UTC()
		in.LastReconcile = &t
	}
	return in, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
