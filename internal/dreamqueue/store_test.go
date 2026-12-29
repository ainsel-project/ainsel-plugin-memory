package dreamqueue

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	q, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	return q, dir
}

func TestOpenStoreRefusesAnEmptyDirAndUsesMemoryDB(t *testing.T) {
	if _, err := OpenStore(""); err == nil {
		t.Fatal("OpenStore(\"\") succeeded")
	}
	_, dir := openTest(t)
	if _, err := os.Stat(filepath.Join(dir, "memory.db")); err != nil {
		t.Fatalf("memory.db: %v", err)
	}
	// Reopening an existing file keeps working.
	q2, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = q2.Close()
}

func TestRunsListsSinceOldestFirst(t *testing.T) {
	q, _ := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	for i, tg := range []string{"a", "b", "c"} {
		if _, err := q.startRun(ctx, Run{RoundID: int64(i), Target: tg, Dreamer: "d-" + tg, TriggerID: "t-" + tg, RequestedAt: t0.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := q.Runs(ctx, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].Target != "b" || runs[1].Target != "c" {
		t.Fatalf("runs = %+v, want b then c", runs)
	}
	if !runs[0].TriggerEnabled || runs[0].Outcome != "" || runs[0].StartedAt != nil || runs[0].RoundID != 1 {
		t.Fatalf("run b = %+v", runs[0])
	}
	all, _ := q.Runs(ctx, time.Time{})
	if all[0].RoundID != 0 {
		t.Fatalf("a run with no round reads round %d", all[0].RoundID)
	}
}

func TestQueueOrderEnqueueAndPutFirst(t *testing.T) {
	q, _ := openTest(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	if err := q.enqueue(ctx, []string{"a", "b"}, 1, now); err != nil {
		t.Fatal(err)
	}
	if err := q.enqueue(ctx, []string{"a", "c"}, 2, now); err != nil {
		t.Fatal(err)
	}
	if err := q.putFirst(ctx, "c", 2, now); err != nil {
		t.Fatal(err)
	}
	if err := q.putFirst(ctx, "d", 0, now); err != nil {
		t.Fatal(err)
	}
	entries, err := q.queue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Target)
	}
	if want := []string{"d", "c", "a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("queue = %v, want %v", got, want)
	}
	if entries[2].RoundID != 1 {
		t.Fatalf("a re-enqueued moved to round %d, want it kept in round 1", entries[2].RoundID)
	}
}

func TestRunKeepsTheInvocationsEventAndItsDuration(t *testing.T) {
	q, _ := openTest(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	id, err := q.startRun(ctx, Run{Target: "a", Dreamer: "d-a", TriggerID: "t-a", RequestedAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	runs, _ := q.Runs(ctx, time.Time{})
	if runs[0].EventID != "" || runs[0].DurationSeconds() != nil {
		t.Fatalf("starting run = %+v, want no event and no duration", runs[0])
	}
	if err := q.setInvocation(ctx, id, "inv-1", "evt-1", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	runs, _ = q.Runs(ctx, time.Time{})
	if runs[0].EventID != "evt-1" || runs[0].DurationSeconds() != nil {
		t.Fatalf("dreaming run = %+v, want evt-1 and no duration while running", runs[0])
	}
	if err := q.finish(ctx, id, OutcomeDone, t0.Add(7*time.Minute+30*time.Second)); err != nil {
		t.Fatal(err)
	}
	runs, _ = q.Runs(ctx, time.Time{})
	if d := runs[0].DurationSeconds(); d == nil || *d != 330 {
		t.Fatalf("duration = %v, want 330", d)
	}
}

func TestOpenStoreAddsTheEventColumnToAnOldTable(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE dream_runs (
		id INTEGER PRIMARY KEY, round_id INTEGER, target TEXT NOT NULL, dreamer TEXT NOT NULL,
		trigger_id TEXT NOT NULL, requested_at INTEGER NOT NULL, invocation_id TEXT NOT NULL DEFAULT '',
		started_at INTEGER, ended_at INTEGER, outcome TEXT NOT NULL DEFAULT '', trigger_enabled INTEGER NOT NULL DEFAULT 0);
		INSERT INTO dream_runs (target, dreamer, trigger_id, requested_at, invocation_id, outcome) VALUES ('a', 'd-a', 't-a', 1, 'inv-old', 'done');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	q, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.Close() }()
	runs, err := q.Runs(context.Background(), time.Time{})
	if err != nil || len(runs) != 1 || runs[0].InvocationID != "inv-old" || runs[0].EventID != "" {
		t.Fatalf("runs = %+v, err %v, want the old run with no event", runs, err)
	}
	q2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopening after the migration: %v", err)
	}
	_ = q2.Close()
}
