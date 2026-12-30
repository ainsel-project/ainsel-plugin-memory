package setup

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestStoreRoundTrip pins the row as the table keeps it: the flags come back as
// booleans, the times as moments, and a row saved twice is one row — the upsert is
// what makes a re-apply and a repair safe to press twice.
func TestStoreRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	last := now.Add(time.Hour)

	in := Install{
		AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: true, AddedSkill: false, WiredAt: now,
		LastReconcile: &last, Drift: "re-attached plugin-memory",
	}
	if err := s.Save(ctx, in); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := s.Save(ctx, in); err != nil {
		t.Fatalf("Save again: %v", err)
	}

	got, err := s.Get(ctx, "a-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.AgentName != "Alpha" || got.GroupID != "g-1" || got.ImageID != "img-1" {
		t.Errorf("identity fields = %+v", got)
	}
	if !got.AddedMCPServer || got.AddedSkill {
		t.Errorf("flags = mcp %v skill %v, want true false", got.AddedMCPServer, got.AddedSkill)
	}
	if !got.WiredAt.Equal(now) {
		t.Errorf("WiredAt = %v, want %v", got.WiredAt, now)
	}
	if got.LastReconcile == nil || !got.LastReconcile.Equal(last) {
		t.Errorf("LastReconcile = %v, want %v", got.LastReconcile, last)
	}
	if got.Drift != "re-attached plugin-memory" {
		t.Errorf("Drift = %q", got.Drift)
	}

	all, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("List returned %d rows, want the one row after a double save", len(all))
	}
}

// TestStoreGetMissingIsNoRowsAndNoError is the answer every caller of Get depends
// on: "nothing wired for this agent" arrives as an empty Install, not an error —
// the caller asks row.AgentID == "" and moves on.
func TestStoreGetMissingIsNoRowsAndNoError(t *testing.T) {
	s := openTestStore(t)

	got, err := s.Get(context.Background(), "nobody")
	if err != nil {
		t.Fatalf("Get of a missing row: %v", err)
	}
	if got.AgentID != "" {
		t.Errorf("got %+v, want the zero Install", got)
	}
}

// TestStoreListOrderAndDelete covers the table's read shape: oldest wiring first —
// what the installs screen shows and what the loop walks — and a delete that leaves
// nothing behind.
func TestStoreListOrderAndDelete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	for i, id := range []string{"a-1", "a-2", "a-3"} {
		if err := s.Save(ctx, Install{
			AgentID: id, AgentName: id, ImageID: "img-1", GroupID: "g-1",
			WiredAt: base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("Save %s: %v", id, err)
		}
	}

	all, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 3 || all[0].AgentID != "a-1" || all[2].AgentID != "a-3" {
		t.Fatalf("List = %+v, want the three rows oldest-first", all)
	}

	if err := s.Delete(ctx, "a-2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	all, _ = s.List(ctx)
	if len(all) != 2 {
		t.Errorf("after Delete, List returned %d rows, want 2", len(all))
	}
	if err := s.Delete(ctx, "a-2"); err != nil {
		t.Errorf("Delete of a gone row should be silent: %v", err)
	}
}

// TestStoreSharesTheActivityFile is the one-volume rule written down: the install
// table opens the same SQLite file the activity log keeps, and both stay readable
// through their own handles.
func TestStoreSharesTheActivityFile(t *testing.T) {
	dir := t.TempDir()
	act, err := activity.Open(dir)
	if err != nil {
		t.Fatalf("activity.Open: %v", err)
	}
	defer func() { _ = act.Close() }()

	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore beside the activity log: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Save(context.Background(), Install{
		AgentID: "a-1", WiredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("Save beside the activity log: %v", err)
	}
}

// TestOpenStoreAddsTheGrantColumnToAnOlderTable: a table made before the tool grant
// existed gets its added_grant column on open, its rows read as claiming no grant, and
// the flag round-trips afterwards.
func TestOpenStoreAddsTheGrantColumnToAnOlderTable(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE installs (
	agent_id TEXT PRIMARY KEY, agent_name TEXT NOT NULL, group_id TEXT NOT NULL, image_id TEXT NOT NULL,
	added_mcp INTEGER NOT NULL, added_skill INTEGER NOT NULL, wired_at INTEGER NOT NULL,
	last_reconcile INTEGER, drift TEXT NOT NULL);
INSERT INTO installs VALUES ('a-old', 'Old', 'g-1', 'img-1', 1, 1, 1, NULL, '');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore on an older table: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	old, err := s.Get(ctx, "a-old")
	if err != nil || old.AgentID != "a-old" || !old.AddedSkill || old.AddedGrant {
		t.Fatalf("old row = %+v, %v; want it read with no grant claimed", old, err)
	}
	old.AddedGrant = true
	if err := s.Save(ctx, old); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, "a-old"); !got.AddedGrant {
		t.Errorf("row = %+v, want the grant claim to round-trip", got)
	}

	// A second open finds the column already there.
	_ = s.Close()
	again, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("second OpenStore: %v", err)
	}
	_ = again.Close()
}
