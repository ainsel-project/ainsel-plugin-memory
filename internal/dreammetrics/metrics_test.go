package dreammetrics

import (
	"context"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
)

var now = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func open(t *testing.T) (*activity.Store, *dreamqueue.Store) {
	t.Helper()
	dir := t.TempDir()
	a, err := activity.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q, err := dreamqueue.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(); _ = q.Close() })
	return a, q
}

func change(tool, target, after string, at time.Time) activity.Change {
	return activity.Change{Dreamer: "d", Target: target, InvocationID: "i", Tool: tool, MemoryID: "m", Before: "b", After: after, At: at}
}

func TestMetricsTotalsAndNights(t *testing.T) {
	a, q := open(t)
	ctx := context.Background()
	yesterday := now.AddDate(0, 0, -1)
	if err := a.RecordChanges(ctx, []activity.Change{
		change("merge_memories", "a1", "survivor", now), change("merge_memories", "a1", "", now), change("merge_memories", "a1", "", now),
		change("update_memory", "a1", "x", yesterday),
		change("delete_memories", "a2", "", yesterday),
		change("delete_memories", "a2", "", now.AddDate(0, 0, -40)), // outside the 7-day window
	}); err != nil {
		t.Fatal(err)
	}
	binds := []dream.Binding{{Dreamer: "d1", Target: "a1"}, {Dreamer: "d2", Target: "a2"}}
	m, err := Build(ctx, a, q, binds, map[string]string{"a1": "Alpha"}, 7, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Nights) != 7 || m.Nights[6].Day != "2026-11-21" || m.Nights[0].Day != "2026-11-15" {
		t.Fatalf("nights = %+v", m.Nights)
	}
	if n := m.Nights[6]; n.Merged != 2 || n.Sharpened != 0 || n.Forgotten != 0 {
		t.Errorf("today = %+v", n)
	}
	if n := m.Nights[5]; n.Merged != 0 || n.Sharpened != 1 || n.Forgotten != 1 {
		t.Errorf("yesterday = %+v", n)
	}
	if m.Totals.Merged != 2 || m.Totals.Sharpened != 1 || m.Totals.Forgotten != 1 {
		t.Errorf("totals = %+v", m.Totals)
	}
	if len(m.Agents) != 2 || m.Agents[0].Name != "Alpha" || m.Agents[0].Merged != 2 || m.Agents[1].Name != "unknown" || m.Agents[1].Forgotten != 1 {
		t.Errorf("agents = %+v", m.Agents)
	}
	if m.Agents[0].ForgetCap != 1 {
		t.Errorf("forget cap of an empty store = %d, want 1", m.Agents[0].ForgetCap)
	}
}

func TestMemoryDeltaFromSnapshots(t *testing.T) {
	a, q := open(t)
	ctx := context.Background()
	for _, p := range []struct {
		d     int
		n, rc int
	}{{-40, 10, 10}, {-5, 100, 10}, {-3, 120, 30}, {-1, 90, 45}} {
		if err := a.RecordMemoryCount(ctx, "a1", now.AddDate(0, 0, p.d), p.n, p.rc); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Build(ctx, a, q, []dream.Binding{{Target: "a1"}}, nil, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	g := m.Agents[0]
	if g.MemoriesNow != 90 || g.MemoryDelta != -10 || g.RecalledShare != 0.5 || g.ForgetCap != 4 {
		t.Errorf("agent = %+v", g)
	}
}

func TestClampDays(t *testing.T) {
	for in, want := range map[int]int{-3: 1, 0: 1, 1: 1, 30: 30, 90: 90, 500: 90} {
		if got := ClampDays(in); got != want {
			t.Errorf("ClampDays(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestMemoryDeltaWithOneOrNoSnapshot(t *testing.T) {
	a, q := open(t)
	ctx := context.Background()
	if err := a.RecordMemoryCount(ctx, "a1", now, 40, 10); err != nil {
		t.Fatal(err)
	}
	m, err := Build(ctx, a, q, []dream.Binding{{Target: "a1"}, {Target: "a2"}}, nil, 30, now)
	if err != nil {
		t.Fatal(err)
	}
	if g := m.Agents[0]; g.MemoriesNow != 40 || g.MemoryDelta != 0 || g.RecalledShare != 0.25 || g.ForgetCap != 2 {
		t.Errorf("one point = %+v", g)
	}
	if g := m.Agents[1]; g.MemoriesNow != 0 || g.MemoryDelta != 0 || g.RecalledShare != 0 || g.ForgetCap != 1 {
		t.Errorf("no point = %+v", g)
	}
}

func TestFoldRunsTotals(t *testing.T) {
	var tot Totals
	last := foldRuns([]dreamqueue.Run{
		{Target: "a1", Outcome: dreamqueue.OutcomeDone},
		{Target: "a1", Outcome: dreamqueue.OutcomeTimedOut},
		{Target: "a2", Outcome: dreamqueue.OutcomeFailedToStart},
		{Target: "a2", Outcome: dreamqueue.OutcomeFailed},
		{Target: "a3", Outcome: dreamqueue.OutcomeTimedOut},
	}, &tot)
	if tot.Runs != 5 || tot.TimedOut != 2 || tot.FailedToStart != 1 {
		t.Errorf("totals = %+v", tot)
	}
	if last["a1"].Outcome != dreamqueue.OutcomeTimedOut || last["a2"].Outcome != dreamqueue.OutcomeFailed {
		t.Errorf("last = %+v", last)
	}
}

func TestRunViewCarriesTheEventAndTheDuration(t *testing.T) {
	started, ended := now, now.Add(90*time.Second)
	v := RunView(dreamqueue.Run{Outcome: dreamqueue.OutcomeDone, InvocationID: "inv-1", EventID: "evt-1", StartedAt: &started, EndedAt: &ended})
	if v.EventID != "evt-1" || v.InvocationID != "inv-1" || v.DurationSeconds == nil || *v.DurationSeconds != 90 {
		t.Errorf("finished = %+v", v)
	}
	if v := RunView(dreamqueue.Run{StartedAt: &started}); v.DurationSeconds != nil {
		t.Errorf("running = %+v, want no duration", v)
	}
	if v := RunView(dreamqueue.Run{Outcome: dreamqueue.OutcomeFailedToStart, EndedAt: &ended}); v.DurationSeconds != nil || v.EventID != "" {
		t.Errorf("failed to start = %+v, want no duration and no event", v)
	}
}
