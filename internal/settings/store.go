// Package settings keeps the plugin's one settings row: whether memory is on for
// every agent on the platform, and which agents are excluded from that. The reconcile
// loop, the MCP handler and the setup API all read it through this store, every time,
// never from a cache, so a change made in the setup UI is in force on the next call.
package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// The pure-Go SQLite driver; the plugin image is distroless with CGO off.
	_ "modernc.org/sqlite"
)

// Settings is the platform-wide memory configuration. MemoryAll turns memory on for
// every agent; Excluded lists the agent resource ids that opt out of it. UpdatedAt and
// UpdatedBy say who last changed the row and when; they live in their own columns, not
// in the JSON body, so they are never mistaken for a setting.
type Settings struct {
	MemoryAll bool      `json:"memoryAll"`
	Excluded  []string  `json:"excluded"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdatedBy string    `json:"updatedBy"`

	// Dreaming: one setting for the whole platform. KeyCipher and KeyNonce hold the
	// sealed LLM key (never the plain key) and are never sent by the API; KeyVersion
	// counts key changes so a binding can tell its credential is stale.
	DreamingOn bool   `json:"dreamingOn"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	CustomURL  string `json:"customUrl"`
	// MaxOutputTokens caps one reply of a dreamer's model, thinking included; 0 leaves
	// the hub's default in place.
	MaxOutputTokens int    `json:"maxOutputTokens"`
	KeyCipher       string `json:"keyCipher,omitempty"`
	KeyNonce        string `json:"keyNonce,omitempty"`
	KeyVersion      int    `json:"keyVersion"`
	Frequency       string `json:"frequency"`
	StartTime       string `json:"startTime"`
	StartWeekday    int    `json:"startWeekday"`
}

// Store keeps the settings table on the same SQLite file as the activity log, the
// install table and the dream bindings. One file because one volume: the chart mounts a
// single PVC at DATA_DIR, and this plugin's own state belongs in one place to back up.
//
// Like the other stores it opens the file as its own handle, capped at one connection,
// with the same busy_timeout, so a write that finds the file locked waits rather than
// fails. The settings change by hand in the setup UI, so contention is not a concern.
type Store struct {
	db *sql.DB
}

// settingsSchema is the settings table. `id = 1` makes it a single row by construction:
// a second row is refused by the engine, not by a check someone could skip. `body` is the
// JSON of every field except the stamps, so a later plan adds a setting by writing a new
// key into it, with no migration. The stamps are UTC nanoseconds like the rest of the plugin.
const settingsSchema = `
CREATE TABLE IF NOT EXISTS settings (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	body       TEXT    NOT NULL,
	updated_at INTEGER NOT NULL,
	updated_by TEXT    NOT NULL
);`

// OpenStore opens the settings table in dir, the same directory and the same file as
// the other stores. An empty dir is a refusal, not a default: a table written to the
// container's read-only root fails at the first write, far from the reason it was asked for.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("settings: dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("settings: cannot create dir %q: %w", dir, err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("settings: cannot open database in %q: %w", dir, err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(context.Background(), settingsSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("settings: cannot create schema in %q: %w", dir, err)
	}
	return &Store{db: db}, nil
}

// Close releases the database handle.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("settings: cannot close database: %w", err)
	}
	return nil
}

// queryer is what both *sql.DB and *sql.Tx offer for reading the one row.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// load reads the row into the typed Settings and the raw body map. A missing row is the
// zero Settings with an empty map, not an error: nobody has configured anything yet.
// Excluded is never nil, so callers and JSON encoding see [] rather than null.
func load(ctx context.Context, q queryer) (Settings, map[string]json.RawMessage, error) {
	var (
		body      string
		updatedAt int64
		out       Settings
	)
	raw := map[string]json.RawMessage{}
	err := q.QueryRowContext(ctx, `SELECT body, updated_at, updated_by FROM settings WHERE id = 1`).
		Scan(&body, &updatedAt, &out.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		out.Excluded = []string{}
		return out, raw, nil
	}
	if err != nil {
		return Settings{}, nil, fmt.Errorf("settings: cannot read row: %w", err)
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return Settings{}, nil, fmt.Errorf("settings: cannot decode body: %w", err)
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return Settings{}, nil, fmt.Errorf("settings: cannot decode body: %w", err)
	}
	out.UpdatedAt = time.Unix(0, updatedAt).UTC()
	if out.Excluded == nil {
		out.Excluded = []string{}
	}
	return out, raw, nil
}

// Get returns the stored settings, or the zero Settings when none were ever written.
func (s *Store) Get(ctx context.Context) (Settings, error) {
	v, _, err := load(ctx, s.db)
	return v, err
}

// Update reads the settings, applies fn, and writes them back in one transaction, so two
// concurrent updates cannot lose each other's change. It stamps UpdatedAt and UpdatedBy,
// drops duplicate ids from Excluded keeping the first of each, and returns what it stored.
//
// The write goes through the raw body map: only the keys this version knows are replaced,
// and every other key is carried over untouched. A later plan adds settings to the same
// body, and an older binary that rewrites the row must not erase them.
func (s *Store) Update(ctx context.Context, by string, fn func(*Settings)) (Settings, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Settings{}, fmt.Errorf("settings: cannot begin update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	v, raw, err := load(ctx, tx)
	if err != nil {
		return Settings{}, err
	}
	fn(&v)
	v.Excluded = dedupe(v.Excluded)
	v.UpdatedAt = time.Now().UTC()
	v.UpdatedBy = by

	if raw["memoryAll"], err = json.Marshal(v.MemoryAll); err != nil {
		return Settings{}, fmt.Errorf("settings: cannot encode memoryAll: %w", err)
	}
	if raw["excluded"], err = json.Marshal(v.Excluded); err != nil {
		return Settings{}, fmt.Errorf("settings: cannot encode excluded: %w", err)
	}
	for key, val := range map[string]any{
		"dreamingOn":      v.DreamingOn,
		"provider":        v.Provider,
		"model":           v.Model,
		"customUrl":       v.CustomURL,
		"maxOutputTokens": v.MaxOutputTokens,
		"keyVersion":      v.KeyVersion,
		"frequency":       v.Frequency,
		"startTime":       v.StartTime,
		"startWeekday":    v.StartWeekday,
	} {
		if raw[key], err = json.Marshal(val); err != nil {
			return Settings{}, fmt.Errorf("settings: cannot encode %s: %w", key, err)
		}
	}
	// The sealed key is omitted when empty, so clearing it removes the keys.
	for key, val := range map[string]string{"keyCipher": v.KeyCipher, "keyNonce": v.KeyNonce} {
		if val == "" {
			delete(raw, key)
		} else if raw[key], err = json.Marshal(val); err != nil {
			return Settings{}, fmt.Errorf("settings: cannot encode %s: %w", key, err)
		}
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return Settings{}, fmt.Errorf("settings: cannot encode body: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO settings (id, body, updated_at, updated_by) VALUES (1, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	body = excluded.body,
	updated_at = excluded.updated_at,
	updated_by = excluded.updated_by`,
		string(body), v.UpdatedAt.UnixNano(), v.UpdatedBy); err != nil {
		return Settings{}, fmt.Errorf("settings: cannot write row: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Settings{}, fmt.Errorf("settings: cannot commit update: %w", err)
	}
	return v, nil
}

// IsExcluded reports whether the agent is on the exclusion list.
func (s *Store) IsExcluded(ctx context.Context, agentID string) (bool, error) {
	v, err := s.Get(ctx)
	if err != nil {
		return false, err
	}
	for _, id := range v.Excluded {
		if id == agentID {
			return true, nil
		}
	}
	return false, nil
}

// dedupe drops repeated ids, keeping the first of each in its original order, and
// always returns a non-nil slice.
func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
