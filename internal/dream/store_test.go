package dream

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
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

// TestBindRoundTrip pins the lookups both ways: the dreamer finds its target and the
// target finds its dreamer. The plugin resolves a dream tool call from the caller's
// agent id through TargetOf on every call, so this round-trip is the whole contract.
func TestBindRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	target, ok, err := s.TargetOf(ctx, "d-1")
	if err != nil || !ok || target != "t-1" {
		t.Errorf("TargetOf(d-1) = %q, %v, %v; want t-1, true, nil", target, ok, err)
	}
	dreamer, ok, err := s.DreamerOf(ctx, "t-1")
	if err != nil || !ok || dreamer != "d-1" {
		t.Errorf("DreamerOf(t-1) = %q, %v, %v; want d-1, true, nil", dreamer, ok, err)
	}
}

// TestUnknownDreamerIsNotFoundNotError: "this agent is not a dreamer" is an answer
// the caller branches on, so it comes back as ok=false with no error.
func TestUnknownDreamerIsNotFoundNotError(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if _, ok, err := s.TargetOf(ctx, "nobody"); err != nil || ok {
		t.Errorf("TargetOf(nobody) ok=%v err=%v, want ok=false err=nil", ok, err)
	}
	if _, ok, err := s.DreamerOf(ctx, "nobody"); err != nil || ok {
		t.Errorf("DreamerOf(nobody) ok=%v err=%v, want ok=false err=nil", ok, err)
	}
}

// TestUnbindIsIdempotent: removing a binding that is already gone is silent, the same
// as removing an install row that is already gone.
func TestUnbindIsIdempotent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := s.Unbind(ctx, "d-1"); err != nil {
		t.Fatalf("Unbind: %v", err)
	}
	if _, ok, _ := s.TargetOf(ctx, "d-1"); ok {
		t.Error("binding still present after Unbind")
	}
	if err := s.Unbind(ctx, "d-1"); err != nil {
		t.Errorf("second Unbind should be silent: %v", err)
	}
}

// TestSecondDreamerForSameTargetFails is the database fact behind "one dreamer per
// target": the UNIQUE constraint on target refuses a second dreamer, so no application
// check can be skipped and leave two.
func TestSecondDreamerForSameTargetFails(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Bind first dreamer: %v", err)
	}
	if err := s.Bind(ctx, Binding{Dreamer: "d-2", Target: "t-1", GroupID: "g-1", CreatedAt: time.Now()}); err == nil {
		t.Fatal("Bind of a second dreamer for t-1 succeeded, want an error")
	}
	if dreamer, ok, _ := s.DreamerOf(ctx, "t-1"); !ok || dreamer != "d-1" {
		t.Errorf("DreamerOf(t-1) = %q, %v after refused bind; want d-1, true", dreamer, ok)
	}
}

// TestStatusAndAllRoundTrip covers the fields Plan 3 fills: SetStatus records the
// reconcile moment and drift, and All returns them back, with the nullable reconcile
// time as a pointer that is nil until set.
func TestStatusAndAllRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	created := time.Now().UTC().Truncate(time.Second)

	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", CreatedAt: created}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	all, err := s.All(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("All = %d rows, err %v; want 1", len(all), err)
	}
	if all[0].LastReconcile != nil {
		t.Errorf("LastReconcile = %v before any status, want nil", all[0].LastReconcile)
	}
	if !all[0].CreatedAt.Equal(created) {
		t.Errorf("CreatedAt = %v, want %v", all[0].CreatedAt, created)
	}

	at := created.Add(time.Hour)
	if err := s.SetStatus(ctx, "d-1", at, "image drifted"); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	all, _ = s.All(ctx)
	if all[0].LastReconcile == nil || !all[0].LastReconcile.Equal(at) {
		t.Errorf("LastReconcile = %v, want %v", all[0].LastReconcile, at)
	}
	if all[0].Drift != "image drifted" {
		t.Errorf("Drift = %q, want %q", all[0].Drift, "image drifted")
	}
}

// TestDataSurvivesReopen: the bindings live in memory.db, so a restart of the plugin
// must find the same dreamer for the same target.
func TestDataSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if target, ok, _ := s2.TargetOf(ctx, "d-1"); !ok || target != "t-1" {
		t.Errorf("after reopen TargetOf(d-1) = %q, %v; want t-1, true", target, ok)
	}
}

// TestSetStatusOnUnboundDreamerIsAnError: a status write for a dreamer with no binding
// is a caller bug, and a silent no-op would hide it, so it is refused.
func TestSetStatusOnUnboundDreamerIsAnError(t *testing.T) {
	s := openTestStore(t)
	if err := s.SetStatus(context.Background(), "nobody", time.Now(), ""); err == nil {
		t.Error("SetStatus for an unbound dreamer succeeded, want an error")
	}
}

// TestBindRefusesAnAgentDreamingForItself: a dreamer bound to itself would consolidate
// its own memories, which the one-way dreamer/target relation exists to rule out.
func TestBindRefusesAnAgentDreamingForItself(t *testing.T) {
	s := openTestStore(t)
	if err := s.Bind(context.Background(), Binding{Dreamer: "a-1", Target: "a-1", GroupID: "g-1", CreatedAt: time.Now()}); err == nil {
		t.Fatal("Bind of a dreamer to itself succeeded, want an error")
	}
	if _, ok, _ := s.TargetOf(context.Background(), "a-1"); ok {
		t.Error("a refused self-binding left a row")
	}
}

// TestBindDefaultsAZeroCreatedAt: a caller that does not know the moment gets now, not
// the year 1 that a zero time stores as a nonsense nanosecond count.
func TestBindDefaultsAZeroCreatedAt(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	before := time.Now().Add(-time.Second)
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1"}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	all, err := s.All(ctx)
	if err != nil || len(all) != 1 {
		t.Fatalf("All = %+v, %v", all, err)
	}
	if all[0].CreatedAt.Before(before) {
		t.Errorf("CreatedAt = %v, want about now", all[0].CreatedAt)
	}
}

func TestTargetOfRefusesADisablingBinding(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, "d-1", time.Now(), DisablingDrift); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.TargetOf(ctx, "d-1"); ok {
		t.Error("TargetOf answered for a disabling binding")
	}
	if d, ok, _ := s.DreamerOf(ctx, "t-1"); !ok || d != "d-1" {
		t.Errorf("DreamerOf = %q %v; want d-1 true", d, ok)
	}
	if all, _ := s.All(ctx); len(all) != 1 || all[0].Drift != DisablingDrift {
		t.Errorf("All = %+v", all)
	}
}

func TestSetStatusNeverOverwritesADisablingRow(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1"}); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if err := s.SetStatus(ctx, "d-1", at, DisablingDrift); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, "d-1", at.Add(time.Hour), "re-granted the dreaming skill"); err != nil {
		t.Fatalf("SetStatus on a disabling row: %v (want a quiet no-op)", err)
	}
	all, _ := s.All(ctx)
	if len(all) != 1 || all[0].Drift != DisablingDrift {
		t.Fatalf("drift = %+v, want it still %q", all, DisablingDrift)
	}
	if err := s.SetStatus(ctx, "missing", at, ""); err == nil {
		t.Fatal("a missing binding must still be refused")
	}
}

func TestSetTriggerKeepsEverythingElse(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", ImageID: "img", TriggerID: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTrigger(ctx, "d-1", "new"); err != nil {
		t.Fatal(err)
	}
	all, _ := s.All(ctx)
	if got := all[0]; got.TriggerID != "new" || got.ImageID != "img" || got.Target != "t-1" || got.GroupID != "g-1" {
		t.Fatalf("binding = %+v", got)
	}
}

func TestSetTriggerSkipsADisablingRowLoudly(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_ = s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", TriggerID: "old", Drift: DisablingDrift})
	if err := s.SetTrigger(ctx, "d-1", "new"); !errors.Is(err, ErrDisabling) {
		t.Fatalf("err = %v, want ErrDisabling", err)
	}
	if all, _ := s.All(ctx); all[0].TriggerID != "old" {
		t.Fatalf("trigger = %q, want untouched", all[0].TriggerID)
	}
}

func TestClearTriggerWorksOnADisablingRow(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	_ = s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1", ImageID: "img", TriggerID: "old", Drift: DisablingDrift})
	if err := s.ClearTrigger(ctx, "d-1"); err != nil {
		t.Fatal(err)
	}
	all, _ := s.All(ctx)
	if got := all[0]; got.TriggerID != "" || got.Drift != DisablingDrift || got.ImageID != "img" || got.Target != "t-1" {
		t.Fatalf("binding = %+v, want only the trigger id cleared", got)
	}
}

func TestClearTriggerRefusesAMissingBinding(t *testing.T) {
	s := openTestStore(t)
	if err := s.ClearTrigger(context.Background(), "nobody"); err == nil {
		t.Fatal("want an error for a dreamer with no binding")
	}
}

func TestIsDreamerCountsADisablingBinding(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if got, err := s.IsDreamer(ctx, "d-1"); err != nil || got {
		t.Fatalf("unbound IsDreamer = %v, %v; want false, nil", got, err)
	}
	if err := s.Bind(ctx, Binding{Dreamer: "d-1", Target: "t-1", GroupID: "g-1"}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IsDreamer(ctx, "d-1"); err != nil || !got {
		t.Fatalf("bound IsDreamer = %v, %v; want true, nil", got, err)
	}
	if err := s.SetStatus(ctx, "d-1", time.Now(), DisablingDrift); err != nil {
		t.Fatal(err)
	}
	if got, err := s.IsDreamer(ctx, "d-1"); err != nil || !got {
		t.Errorf("disabling IsDreamer = %v, %v; want true, nil", got, err)
	}
	if got, _ := s.IsDreamer(ctx, "t-1"); got {
		t.Error("a target is not a dreamer")
	}
}

// TestOldBindingsTableGainsColumns opens a database holding the #33 schema (no
// key_version, no llm) and checks the new columns appear, old rows read zero values and
// SetLLM works.
func TestOldBindingsTableGainsColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE dream_bindings (
	dreamer        TEXT    PRIMARY KEY,
	target         TEXT    NOT NULL UNIQUE,
	group_id       TEXT    NOT NULL,
	image_id       TEXT    NOT NULL DEFAULT '',
	trigger_id     TEXT    NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL,
	last_reconcile INTEGER,
	drift          TEXT    NOT NULL DEFAULT ''
);
INSERT INTO dream_bindings (dreamer, target, group_id, created_at) VALUES ('d-1', 't-1', 'g-1', 1);`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	all, err := s.All(ctx)
	if err != nil || len(all) != 1 || all[0].KeyVersion != 0 || all[0].LLM != "" {
		t.Fatalf("All = %+v, %v; want one row with zero KeyVersion and LLM", all, err)
	}
	if err := s.SetLLM(ctx, "d-1", 3, "anthropic|m|"); err != nil {
		t.Fatalf("SetLLM: %v", err)
	}
	all, _ = s.All(ctx)
	if all[0].KeyVersion != 3 || all[0].LLM != "anthropic|m|" {
		t.Errorf("after SetLLM = %+v", all[0])
	}
	if err := s.SetLLM(ctx, "nobody", 1, "x"); err == nil {
		t.Error("SetLLM for a missing dreamer succeeded, want an error")
	}
	// Opening again must not fail on the columns already being there.
	s2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("second OpenStore: %v", err)
	}
	_ = s2.Close()
}
