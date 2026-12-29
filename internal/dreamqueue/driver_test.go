package dreamqueue

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// clock is the fake clock the driver reads; tests move it by hand.
type clock struct{ t time.Time }

func (c *clock) Now() time.Time      { return c.t }
func (c *clock) Add(d time.Duration) { c.t = c.t.Add(d) }
func (c *clock) Set(t time.Time)     { c.t = t }

type env struct {
	t     *testing.T
	ctx   context.Context
	dir   string
	hub   *setup.FakeHub
	binds *dream.Store
	set   *settings.Store
	q     *Store
	clk   *clock
	d     *Driver
}

// newEnv binds one dreamer per target ("d-<target>", trigger "t-<target>"), turns
// dreaming on with the start time twelve hours away (so no scheduled round interferes
// unless a test sets one), and sets the clock to the settings' change time.
func newEnv(t *testing.T, targets ...string) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	binds, err := dream.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	q, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, ctx: ctx, dir: dir, binds: binds, set: set, q: q, clk: &clock{},
		hub: &setup.FakeHub{Groups: []string{"g", "h"}, Triggers: map[string]bool{}, InvocationsByAgent: map[string][]setup.Invocation{}}}
	t.Cleanup(func() { _ = e.q.Close(); _ = set.Close(); _ = binds.Close() })
	for _, tg := range targets {
		e.bind(tg)
	}
	first, err := set.Update(ctx, "me", func(v *settings.Settings) { v.DreamingOn = true })
	if err != nil {
		t.Fatal(err)
	}
	s, err := set.Update(ctx, "me", func(v *settings.Settings) {
		v.StartTime = first.UpdatedAt.Add(12 * time.Hour).Format("15:04")
	})
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Set(s.UpdatedAt)
	e.d = &Driver{Hub: e.hub, Binds: binds, Settings: set, Q: q, Now: e.clk.Now}
	return e
}

func (e *env) bind(target string) {
	e.t.Helper()
	e.bindIn(target, "g")
}

func (e *env) bindIn(target, group string) {
	e.t.Helper()
	if err := e.binds.Bind(e.ctx, dream.Binding{Dreamer: "d-" + target, Target: target, GroupID: group, TriggerID: "t-" + target}); err != nil {
		e.t.Fatal(err)
	}
	e.hub.Triggers["t-"+target] = true
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.d.Tick(e.ctx); err != nil {
		e.t.Fatalf("tick at %s: %v", e.clk.t.Format(time.RFC3339), err)
	}
}

// enables lists the triggers the driver enabled, in order.
func (e *env) enables() []string {
	var out []string
	for _, u := range e.hub.TriggerUpdates {
		if u.Update.Enabled != nil && *u.Update.Enabled {
			out = append(out, u.TriggerID)
		}
	}
	return out
}

// updates lists every trigger write as "<trigger> on|off".
func (e *env) updates() []string {
	var out []string
	for _, u := range e.hub.TriggerUpdates {
		v := "?"
		if u.Update.Enabled != nil {
			v = map[bool]string{true: "on", false: "off"}[*u.Update.Enabled]
		}
		out = append(out, u.TriggerID+" "+v)
	}
	return out
}

func (e *env) enabled(target string) bool {
	on, _ := e.hub.TriggerState("t-" + target)
	return on
}

// invoke is the hub starting the dreamer's invocation now.
func (e *env) invoke(target, id, status string) {
	inv := setup.Invocation{ID: id, EventID: "evt-" + id, Status: status, StartTime: e.clk.t}
	if inv.Terminal() {
		end := e.clk.t
		inv.EndTime = &end
	}
	e.hub.InvocationsByAgent["d-"+target] = append(e.hub.InvocationsByAgent["d-"+target], inv)
}

// end is the hub ending the invocation now.
func (e *env) end(target, id, status string) {
	invs := e.hub.InvocationsByAgent["d-"+target]
	for i := range invs {
		if invs[i].ID == id {
			end := e.clk.t
			invs[i].Status, invs[i].EndTime = status, &end
		}
	}
}

func (e *env) runs() []Run {
	e.t.Helper()
	runs, err := e.q.Runs(e.ctx, time.Time{})
	if err != nil {
		e.t.Fatal(err)
	}
	return runs
}

func (e *env) lastRun(target string) Run {
	e.t.Helper()
	var out Run
	found := false
	for _, r := range e.runs() {
		if r.Target == target {
			out, found = r, true
		}
	}
	if !found {
		e.t.Fatalf("no run for %s", target)
	}
	return out
}

func (e *env) rounds() int {
	e.t.Helper()
	var n int
	if err := e.q.db.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM dream_rounds`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) states() map[string]QueueState {
	e.t.Helper()
	sts, err := e.d.States(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]QueueState{}
	for _, s := range sts {
		out[s.Target] = s
	}
	return out
}

func (e *env) queued() []string {
	e.t.Helper()
	entries, err := e.q.queue(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, x := range entries {
		out = append(out, x.Target)
	}
	return out
}

// schedule sets the start time to the minute two minutes from now and returns the
// round's due time.
func (e *env) scheduleSoon() time.Time {
	e.t.Helper()
	s, err := e.set.Update(e.ctx, "me", func(v *settings.Settings) {
		v.StartTime = e.clk.t.Add(2 * time.Minute).Format("15:04")
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return settings.NextRoundAt(s, s.UpdatedAt)
}

func (e *env) runNowAll() {
	e.t.Helper()
	if err := e.d.RunNowAll(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func TestOnlyOneDreamRunsAtATime(t *testing.T) {
	e := newEnv(t, "c", "a", "b")
	e.runNowAll()
	targets := []string{"a", "b", "c"}
	for i := 0; i < 60; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()

		open, finished := 0, 0
		for _, r := range e.runs() {
			if r.Outcome == "" {
				open++
			} else {
				finished++
			}
		}
		if open > 1 {
			t.Fatalf("tick %d: %d runs without an outcome", i, open)
		}
		if n := len(e.enables()); n > finished+1 {
			t.Fatalf("tick %d: %d enables with only %d runs finished", i, n, finished)
		}
		on := 0
		for _, tg := range targets {
			if e.enabled(tg) {
				on++
			}
		}
		if on > 1 {
			t.Fatalf("tick %d: %d triggers enabled at once", i, on)
		}

		// The hub: an enabled trigger fires once per enable; a run takes two minutes.
		for _, tg := range targets {
			invs := e.hub.InvocationsByAgent["d-"+tg]
			fired := 0
			for _, x := range e.enables() {
				if x == "t-"+tg {
					fired++
				}
			}
			if e.enabled(tg) && len(invs) < fired {
				e.invoke(tg, "inv-"+tg, "running")
			}
			for _, inv := range invs {
				if !inv.Terminal() && e.clk.t.Sub(inv.StartTime) >= 2*time.Minute {
					e.end(tg, inv.ID, "success")
				}
			}
		}
	}
	if got, want := e.enables(), []string{"t-a", "t-b", "t-c"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
	for _, tg := range targets {
		if r := e.lastRun(tg); r.Outcome != OutcomeDone || r.TriggerEnabled {
			t.Errorf("%s: outcome %q, trigger owed %v", tg, r.Outcome, r.TriggerEnabled)
		}
	}
}

func TestStartSetsTheTriggerForTheDatedMinuteTwoMinutesOut(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{time.Date(2026, 11, 21, 10, 15, 30, 0, time.UTC), "17 10 21 11 *"},
		{time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC), "1 0 1 1 *"},
		{time.Date(2026, 2, 28, 23, 58, 59, 0, time.FixedZone("x", 3600)), "0 23 28 2 *"},
	} {
		if got := startSchedule(c.now); got != c.want {
			t.Errorf("startSchedule(%s) = %q, want %q", c.now, got, c.want)
		}
	}

	e := newEnv(t, "a")
	e.clk.Set(time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC))
	e.runNowAll()
	e.tick()
	on, sched := e.hub.TriggerState("t-a")
	if !on || sched != "1 0 1 1 *" {
		t.Fatalf("trigger enabled %v schedule %q, want enabled at \"1 0 1 1 *\"", on, sched)
	}
	if r := e.lastRun("a"); !r.TriggerEnabled || !r.RequestedAt.Equal(e.clk.t) {
		t.Fatalf("run = %+v, want the enable recorded at now", r)
	}
}

func (e *env) seedRun(target, outcome string, ended time.Time) {
	e.t.Helper()
	id, err := e.q.startRun(e.ctx, Run{Target: target, Dreamer: "d-" + target, TriggerID: "t-" + target, RequestedAt: ended.Add(-time.Minute)})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.q.clearTriggerEnabled(e.ctx, id); err != nil {
		e.t.Fatal(err)
	}
	if err := e.q.finish(e.ctx, id, outcome, ended); err != nil {
		e.t.Fatal(err)
	}
}

func TestRoundOrderIsLeastRecentlyDreamed(t *testing.T) {
	e := newEnv(t, "a", "b", "c", "d")
	now := e.clk.t
	e.seedRun("a", OutcomeDone, now.Add(-1*time.Hour))
	e.seedRun("c", OutcomeDone, now.Add(-2*time.Hour))
	e.seedRun("b", OutcomeFailed, now.Add(-30*time.Minute)) // a failure is not a dream
	// d has never dreamed either; b and d tie and go by target id.
	e.clk.Set(e.scheduleSoon())
	e.tick()
	if e.rounds() != 1 {
		t.Fatalf("rounds = %d, want the scheduled round", e.rounds())
	}
	st := e.states()
	if st["b"].State != StateStarting {
		t.Fatalf("b = %+v, want starting", st["b"])
	}
	if st["d"].Position != 1 || st["c"].Position != 2 || st["a"].Position != 3 {
		t.Fatalf("positions d=%d c=%d a=%d, want 1 2 3", st["d"].Position, st["c"].Position, st["a"].Position)
	}
}

func TestDueRoundSkippedWhileThePreviousIsUnfinished(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	due1 := e.scheduleSoon()
	e.clk.Set(due1)
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "running")
	e.tick()

	// The next round is due while a still dreams (it hangs) and b, c are queued.
	due2 := due1.Add(24 * time.Hour)
	e.clk.Set(due2)
	e.tick()
	if e.rounds() != 1 {
		t.Fatalf("rounds = %d, want the due round skipped", e.rounds())
	}
	if r := e.lastRun("a"); r.Outcome != OutcomeTimedOut {
		t.Fatalf("a = %q, want timed-out", r.Outcome)
	}
	e.clk.Add(30 * time.Second)
	e.tick() // b starts a tick after a was given up on

	// Finish the first round; the skipped round must not start late.
	for _, tg := range []string{"b", "c"} {
		e.clk.Add(30 * time.Second)
		e.invoke(tg, "inv-"+tg, "success")
		e.tick()
	}
	for i := 0; i < 4; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	if got, want := e.enables(), []string{"t-a", "t-b", "t-c"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
	if e.rounds() != 1 {
		t.Fatalf("rounds = %d, want the skipped round not started late", e.rounds())
	}

	e.clk.Set(due2.Add(24 * time.Hour))
	e.tick()
	if e.rounds() != 2 {
		t.Fatalf("rounds = %d, want the following round started", e.rounds())
	}
}

func TestStartTimeoutMarksFailedToStartAndMovesOn(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(StartTimeout - time.Second)
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables before the timeout = %v", got)
	}
	e.clk.Add(time.Second)
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || r.TriggerEnabled {
		t.Fatalf("a = %q, owed %v, want failed-to-start with the trigger off", r.Outcome, r.TriggerEnabled)
	}
	if e.enabled("a") {
		t.Fatal("t-a still enabled")
	}
	if got, want := e.updates(), []string{"t-a on", "t-a off"}; !slices.Equal(got, want) {
		t.Fatalf("updates = %v, want %v (disable, and no start in the same tick)", got, want)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.updates(), []string{"t-a on", "t-a off", "t-b on"}; !slices.Equal(got, want) {
		t.Fatalf("updates = %v, want %v", got, want)
	}
}

func TestHangTimeoutMovesOn(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	start := e.clk.t
	e.invoke("a", "inv-a", "running")
	e.tick()
	if e.enabled("a") {
		t.Fatal("trigger still enabled after the invocation was seen")
	}
	e.clk.Set(start.Add(HangTimeout - time.Second))
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables before the hang timeout = %v", got)
	}
	e.clk.Set(start.Add(HangTimeout))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeTimedOut {
		t.Fatalf("a = %q, want timed-out", r.Outcome)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want nothing started in the tick that gave up on a", got)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a", "t-b"}) {
		t.Fatalf("enables = %v, want b started", got)
	}
}

func TestRunNowOneJumpsTheQueue(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	e.runNowAll()
	e.tick()
	if err := e.d.RunNowOne(e.ctx, "c"); err != nil {
		t.Fatal(err)
	}
	st := e.states()
	if st["a"].State != StateStarting || st["c"].Position != 1 || st["b"].Position != 2 {
		t.Fatalf("states = %+v, want a starting, then c, then b", st)
	}
	if err := e.d.RunNowOne(e.ctx, "nobody"); !errors.Is(err, ErrNoDreamer) {
		t.Fatalf("RunNowOne(nobody) = %v, want ErrNoDreamer", err)
	}
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "success")
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-c"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}

func TestRunNowAllDuringARoundQueuesOnlyTheRest(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "success")
	e.tick() // a done, b starting
	e.bind("d")
	e.runNowAll()
	if got, want := e.queued(), []string{"c", "d"}; !slices.Equal(got, want) {
		t.Fatalf("queue = %v, want %v", got, want)
	}
	if e.rounds() != 1 {
		t.Fatalf("rounds = %d, want the running round extended", e.rounds())
	}
	if st := e.states(); st["b"].State != StateStarting || st["a"].State != StateIdle {
		t.Fatalf("states = %+v", st)
	}
}

func TestRestartResumesWaitingOnTheRecordedInvocation(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "running")
	e.tick()
	writes := len(e.hub.TriggerUpdates)

	// The plugin restarts: a new store handle, a new driver.
	if err := e.q.Close(); err != nil {
		t.Fatal(err)
	}
	q2, err := OpenStore(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.q = q2
	e.d = &Driver{Hub: e.hub, Binds: e.binds, Settings: e.set, Q: q2, Now: e.clk.Now}
	for i := 0; i < 20; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	if n := len(e.hub.TriggerUpdates); n != writes {
		t.Fatalf("trigger writes %v after restart while a still runs", e.updates()[writes:])
	}
	if st := e.states(); st["a"].State != StateDreaming {
		t.Fatalf("a = %+v, want dreaming", st["a"])
	}
	e.end("a", "inv-a", "success")
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeDone || r.InvocationID != "inv-a" || r.EventID != "evt-inv-a" {
		t.Fatalf("a = %+v, want done on inv-a with its event", r)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a", "t-b"}) {
		t.Fatalf("enables = %v, want b started after a ended", got)
	}
}

func TestTornDownTargetLeavesTheQueue(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	e.runNowAll()
	e.tick() // a starting
	if err := e.binds.Unbind(e.ctx, "d-a"); err != nil {
		t.Fatal(err)
	}
	if err := e.binds.Unbind(e.ctx, "d-b"); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(30 * time.Second)
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeCancelled || r.TriggerEnabled {
		t.Fatalf("a = %q, owed %v, want cancelled with nothing owed", r.Outcome, r.TriggerEnabled)
	}
	if e.enabled("a") {
		t.Fatal("t-a still enabled")
	}
	if got := e.queued(); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("queue = %v, want b gone and c waiting a tick", got)
	}
	e.clk.Add(30 * time.Second)
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a", "t-c"}) {
		t.Fatalf("enables = %v", got)
	}
	if st := e.states(); len(st) != 1 || st["c"].State != StateStarting {
		t.Fatalf("states = %+v, want only c, starting", st)
	}
}

func TestFailedDisableIsRetriedFirst(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "success")
	e.hub.UpdateTriggerFailNext = 1
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick with a failing disable succeeded")
	}
	if !e.enabled("a") {
		t.Fatal("t-a disabled although the PUT failed")
	}
	if r := e.lastRun("a"); !r.TriggerEnabled || r.InvocationID != "inv-a" {
		t.Fatalf("a = %+v, want the invocation recorded and the disable owed", r)
	}
	e.clk.Add(30 * time.Second)
	e.tick()
	if got, want := e.updates(), []string{"t-a on", "t-a off", "t-b on"}; !slices.Equal(got, want) {
		t.Fatalf("updates = %v, want %v", got, want)
	}
	if r := e.lastRun("a"); r.Outcome != OutcomeDone || r.TriggerEnabled {
		t.Fatalf("a = %+v, want done with nothing owed", r)
	}
}

func TestTurningOnAfterTodaysStartWaitsForTheNextOne(t *testing.T) {
	e := newEnv(t, "a")
	turnedOn := e.clk.t
	startedToday := turnedOn.Add(-time.Hour).Truncate(time.Minute)
	s, err := e.set.Update(e.ctx, "me", func(v *settings.Settings) { v.StartTime = startedToday.Format("15:04") })
	if err != nil {
		t.Fatal(err)
	}
	e.clk.Set(s.UpdatedAt.Add(time.Minute))
	e.tick()
	want := startedToday.Add(24 * time.Hour)
	e.clk.Set(want.Add(-time.Minute))
	e.tick()
	if e.rounds() != 0 || len(e.enables()) != 0 {
		t.Fatalf("rounds %d enables %v before the next start", e.rounds(), e.enables())
	}
	e.clk.Set(want)
	e.tick()
	if e.rounds() != 1 || !slices.Equal(e.enables(), []string{"t-a"}) {
		t.Fatalf("rounds %d enables %v at the next start", e.rounds(), e.enables())
	}
}

func TestDreamingOffStopsStartingButFinishesWatching(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "running")
	if _, err := e.set.Update(e.ctx, "me", func(v *settings.Settings) { v.DreamingOn = false }); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if r := e.lastRun("a"); r.InvocationID != "inv-a" || r.TriggerEnabled || e.enabled("a") {
		t.Fatalf("a = %+v, want the invocation recorded and the trigger off", r)
	}
	e.clk.Add(30 * time.Second)
	e.end("a", "inv-a", "success")
	e.tick()
	for i := 0; i < 10; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	if r := e.lastRun("a"); r.Outcome != OutcomeDone {
		t.Fatalf("a = %q, want done", r.Outcome)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want nothing started while off", got)
	}
	if err := e.d.RunNowAll(e.ctx); !errors.Is(err, ErrDreamingOff) {
		t.Fatalf("RunNowAll while off = %v, want ErrDreamingOff", err)
	}
}

func TestEnableThatErrsButLandedIsWatched(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.hub.UpdateTriggerLandThenFailNext = 1
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick with a failing enable succeeded")
	}
	if r := e.lastRun("a"); r.Outcome != "" || !r.TriggerEnabled {
		t.Fatalf("a = %+v, want the run left open with the trigger owed", r)
	}
	for i := 0; i < 4; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	e.invoke("a", "inv-a", "running")
	e.clk.Add(30 * time.Second)
	e.tick()
	if r := e.lastRun("a"); r.InvocationID != "inv-a" || r.TriggerEnabled || e.enabled("a") {
		t.Fatalf("a = %+v, want inv-a claimed and the trigger off", r)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want no second enable while a dreams", got)
	}
	e.end("a", "inv-a", "success")
	e.clk.Add(30 * time.Second)
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a", "t-b"}) {
		t.Fatalf("enables = %v, want b after a ended", got)
	}
}

func TestTurningOffClearsTheQueue(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	e.runNowAll()
	e.tick() // a starting; b, c queued
	if _, err := e.set.Update(e.ctx, "me", func(v *settings.Settings) { v.DreamingOn = false }); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "success")
	e.tick()
	if got := e.queued(); len(got) != 0 {
		t.Fatalf("queue = %v after turning off, want empty", got)
	}
	if r := e.lastRun("a"); r.Outcome != OutcomeDone {
		t.Fatalf("a = %q, want the in-flight run finished", r.Outcome)
	}
	if _, err := e.set.Update(e.ctx, "me", func(v *settings.Settings) { v.DreamingOn = true }); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want the old queue not resumed", got)
	}
	for tg, st := range e.states() {
		if st.State != StateIdle {
			t.Errorf("%s = %+v, want idle", tg, st)
		}
	}
}

func TestRestartWhileStartingKeepsTheStartTimeout(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	requested := e.clk.t
	if err := e.q.Close(); err != nil {
		t.Fatal(err)
	}
	q2, err := OpenStore(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	e.q = q2
	e.d = &Driver{Hub: e.hub, Binds: e.binds, Settings: e.set, Q: q2, Now: e.clk.Now}
	for e.clk.t.Before(requested.Add(StartTimeout - 30*time.Second)) {
		e.clk.Add(30 * time.Second)
		e.tick()
	}
	if got := e.updates(); !slices.Equal(got, []string{"t-a on"}) {
		t.Fatalf("updates = %v after restart while a starts, want none", got)
	}
	e.clk.Set(requested.Add(StartTimeout))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || e.enabled("a") {
		t.Fatalf("a = %+v, want failed-to-start with the trigger off", r)
	}
}

func TestSameTargetTwiceDoesNotReclaimTheEarlierInvocation(t *testing.T) {
	e := newEnv(t, "a")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a1", "success")
	e.tick()
	if err := e.d.RunNowOne(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(30 * time.Second)
	e.tick() // the second run starts; inv-a1 is inside its one-minute window
	e.clk.Add(30 * time.Second)
	e.tick()
	runs := e.runs()
	if len(runs) != 2 || runs[1].Outcome != "" || runs[1].InvocationID != "" {
		t.Fatalf("runs = %+v, want the second run still starting, no invocation", runs)
	}
	e.clk.Add(time.Minute)
	e.invoke("a", "inv-a2", "running")
	e.tick()
	if r := e.lastRun("a"); r.InvocationID != "inv-a2" {
		t.Fatalf("second run claimed %q, want inv-a2", r.InvocationID)
	}
}

func TestConcurrentCallsAreSafe(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	var wg sync.WaitGroup
	errs := make(chan error, 400)
	call := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if err := f(); err != nil {
					errs <- err
				}
			}
		}()
	}
	call(func() error { return e.d.Tick(e.ctx) })
	call(func() error { return e.d.RunNowAll(e.ctx) })
	call(func() error { return e.d.RunNowOne(e.ctx, "b") })
	call(func() error { _, err := e.d.States(e.ctx); return err })
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	open := 0
	for _, r := range e.runs() {
		if r.Outcome == "" {
			open++
		}
	}
	if open > 1 || len(e.enables()) > 1 {
		t.Fatalf("%d open runs, enables %v, want at most one", open, e.enables())
	}
}

func TestCurrentRoundCountsDistinctFinishedTargets(t *testing.T) {
	e := newEnv(t, "a", "b", "c")
	now := e.clk.Now()
	round, err := e.q.addRound(e.ctx, now, ReasonRunNow)
	if err != nil {
		t.Fatal(err)
	}
	// a dreamed twice in the round (a run-now-one after its turn), b once, c still queued.
	for _, tg := range []string{"a", "a", "b"} {
		id, err := e.q.startRun(e.ctx, Run{RoundID: round, Target: tg, Dreamer: "d-" + tg, TriggerID: "t-" + tg, RequestedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.q.finish(e.ctx, id, OutcomeDone, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.q.enqueue(e.ctx, []string{"c", "a"}, round, now); err != nil {
		t.Fatal(err)
	}
	p, err := e.q.CurrentRound(e.ctx)
	if err != nil || p == nil {
		t.Fatalf("CurrentRound = %v, %v", p, err)
	}
	if p.Done != 2 || p.Total != 3 {
		t.Fatalf("done/total = %d/%d, want 2/3", p.Done, p.Total)
	}
}

// slowHub blocks the background credential, the first hub call of a Tick, until released.
type slowHub struct {
	setup.Hub
	entered chan struct{}
	release chan struct{}
}

func (h *slowHub) BackgroundCredential(ctx context.Context) (string, error) {
	close(h.entered)
	<-h.release
	return h.Hub.BackgroundCredential(ctx)
}

func TestStatusReadsDoNotWaitForATickInsideAHubCall(t *testing.T) {
	e := newEnv(t, "a")
	slow := &slowHub{Hub: e.hub, entered: make(chan struct{}), release: make(chan struct{})}
	e.d.Hub = slow
	done := make(chan error, 1)
	go func() { done <- e.d.Tick(e.ctx) }()
	<-slow.entered
	read := make(chan error, 1)
	go func() {
		if _, err := e.d.NextRoundAt(e.ctx); err != nil {
			read <- err
			return
		}
		_, err := e.d.States(e.ctx)
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(slow.release)
		t.Fatal("NextRoundAt or States blocked behind a Tick inside a hub call")
	}
	close(slow.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableStartHandsOffAtTheHangTimeout(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	requested := e.clk.t
	e.hub.ListInvocationsErr = setup.ServerErr()
	e.clk.Set(requested.Add(StartTimeout))
	e.tick()
	// The hub cannot show whether a started: the trigger goes off, the run stays open.
	if r := e.lastRun("a"); r.Outcome != "" || r.TriggerEnabled || e.enabled("a") {
		t.Fatalf("a = %+v at the start timeout, want still open with the trigger off", r)
	}
	e.clk.Set(requested.Add(HangTimeout - time.Second))
	e.tick()
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v before the hang timeout, want nothing else started", got)
	}
	e.clk.Set(requested.Add(HangTimeout))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeTimedOut {
		t.Fatalf("a = %q, want timed-out at the hang timeout", r.Outcome)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v (the queue moved on)", got, want)
	}
}

func TestReadableEmptyLookupAfterErrorsFailsToStartAtOnce(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	requested := e.clk.t
	e.hub.ListInvocationsErr = setup.ServerErr()
	for m := 2; m <= 5; m++ {
		e.clk.Set(requested.Add(time.Duration(m) * time.Minute))
		e.tick()
	}
	if r := e.lastRun("a"); r.Outcome != "" {
		t.Fatalf("a = %q after unreadable looks, want still open", r.Outcome)
	}
	e.hub.ListInvocationsErr = nil
	e.clk.Set(requested.Add(6 * time.Minute))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || e.enabled("a") {
		t.Fatalf("a = %+v, want failed-to-start at +6 with the trigger off", r)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}

func TestEmptyLookupSurvivesAFailedDisable(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	requested := e.clk.t
	// A successful empty look past the start timeout, but the disable fails.
	e.clk.Set(requested.Add(StartTimeout))
	e.hub.UpdateTriggerFailNext = 1
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick with a failing disable succeeded")
	}
	// The next look fails; the recorded empty look still decides.
	e.hub.ListInvocationsErr = setup.ServerErr()
	e.clk.Add(DriverTick)
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || r.TriggerEnabled {
		t.Fatalf("a = %+v, want failed-to-start with nothing owed", r)
	}
}

func TestUnreadableGroupsStillWatchButStartNothing(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "success")
	e.hub.UpdateTriggerFailNext = 1
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick with a failing disable succeeded")
	}
	if r := e.lastRun("a"); !r.TriggerEnabled {
		t.Fatalf("a = %+v, want the disable owed", r)
	}

	e.hub.PluginGroupsErr = setup.ServerErr()
	e.clk.Add(DriverTick)
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick without groups reported no error")
	}
	if r := e.lastRun("a"); r.TriggerEnabled || r.Outcome != OutcomeDone || e.enabled("a") {
		t.Fatalf("a = %+v, want the owed disable retried and the run finished", r)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want nothing started without groups", got)
	}
	if got := e.queued(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("queue = %v, want b kept", got)
	}

	e.hub.PluginGroupsErr = nil
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}

func TestUnreadableInvocationsStillEndTheRunAtTheHangTimeout(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick()
	e.clk.Add(30 * time.Second)
	start := e.clk.t
	e.invoke("a", "inv-a", "running")
	e.tick()
	e.hub.ListInvocationsErr = setup.ServerErr()
	e.clk.Set(start.Add(HangTimeout - time.Second))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != "" {
		t.Fatalf("a = %q before the hang timeout, want still dreaming", r.Outcome)
	}
	e.clk.Set(start.Add(HangTimeout))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeTimedOut {
		t.Fatalf("a = %q, want timed-out", r.Outcome)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}

func TestRefusedEnableIsFailedToStartAtOnce(t *testing.T) {
	for name, refusal := range map[string]error{
		"400": setup.BadRequestErr(),
		"403": setup.ForbiddenErr(),
		"404": setup.GoneErr("t-a"),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "a", "b")
			e.runNowAll()
			e.hub.UpdateTriggerErr = refusal
			e.tick()
			e.hub.UpdateTriggerErr = nil
			if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || r.TriggerEnabled {
				t.Fatalf("a = %+v, want failed-to-start with nothing owed", r)
			}
			e.clk.Add(DriverTick)
			e.tick()
			if got, want := e.updates(), []string{"t-b on"}; !slices.Equal(got, want) {
				t.Fatalf("updates = %v, want %v (b started a tick later, no disable for a)", got, want)
			}
		})
	}
}

func TestEnableFailingWithAServerErrorKeepsTheRunOpen(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.hub.UpdateTriggerFailNext = 1
	if err := e.d.Tick(e.ctx); err == nil {
		t.Fatal("tick with a 5xx enable succeeded")
	}
	if r := e.lastRun("a"); r.Outcome != "" || !r.TriggerEnabled {
		t.Fatalf("a = %+v, want the run left open with the trigger owed", r)
	}
}

func TestOutOfGroupBindingDoesNotStallTheOthers(t *testing.T) {
	e := newEnv(t)
	e.bindIn("a", "h")
	e.bind("b")
	e.bindIn("c", "h")
	e.runNowAll()
	e.tick() // a starting; b, c queued
	requested := e.clk.t

	// The plugin loses group h: its triggers refuse every write.
	e.hub.Groups = []string{"g"}
	e.hub.ForbiddenTriggers = map[string]bool{"t-a": true, "t-c": true}
	e.clk.Add(DriverTick)
	e.tick()
	if got := e.queued(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("queue = %v, want c dropped as out of the plugin's groups", got)
	}
	e.clk.Set(requested.Add(StartTimeout))
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeFailedToStart || !r.TriggerEnabled {
		t.Fatalf("a = %+v, want failed-to-start with the disable still owed", r)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v (the owed disable does not block starts)", got, want)
	}
	if r := e.lastRun("a"); !r.TriggerEnabled {
		t.Fatalf("a = %+v, want the disable still owed while h is lost", r)
	}

	// A new round queues only the bindings the plugin may act for.
	e.clk.Add(30 * time.Second)
	e.invoke("b", "inv-b", "success")
	e.tick()
	e.runNowAll()
	if got := e.queued(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("queue = %v, want only b", got)
	}

	// Group h comes back: the owed disable goes through.
	e.hub.Groups = []string{"g", "h"}
	e.hub.ForbiddenTriggers = nil
	e.clk.Add(DriverTick)
	e.tick()
	if r := e.lastRun("a"); r.TriggerEnabled || e.enabled("a") {
		t.Fatalf("a = %+v, want the owed disable done once h is back", r)
	}
}

func TestCancelledRunStartsNothingInTheSameTick(t *testing.T) {
	e := newEnv(t, "a", "b")
	e.runNowAll()
	e.tick() // a starting
	if err := e.binds.Unbind(e.ctx, "d-a"); err != nil {
		t.Fatal(err)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if r := e.lastRun("a"); r.Outcome != OutcomeCancelled {
		t.Fatalf("a = %q, want cancelled", r.Outcome)
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want nothing started in the tick that cancelled a", got)
	}
	e.clk.Add(DriverTick)
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}

func TestRoundLessRunDoesNotSkipTheScheduledRound(t *testing.T) {
	e := newEnv(t, "a", "b")
	if err := e.d.RunNowOne(e.ctx, "a"); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.clk.Add(30 * time.Second)
	e.invoke("a", "inv-a", "running")
	e.tick()
	if r := e.lastRun("a"); r.RoundID != 0 || r.InvocationID != "inv-a" {
		t.Fatalf("a = %+v, want a round-less run dreaming", r)
	}

	e.clk.Set(e.scheduleSoon())
	e.tick()
	if e.rounds() != 1 {
		t.Fatalf("rounds = %d, want the scheduled round started", e.rounds())
	}
	if got := e.enables(); !slices.Equal(got, []string{"t-a"}) {
		t.Fatalf("enables = %v, want nothing started while a dreams", got)
	}
	if got := e.queued(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("queue = %v, want the round without a, which was dreaming when it started", got)
	}
	e.clk.Add(30 * time.Second)
	e.end("a", "inv-a", "success")
	e.tick()
	if got, want := e.enables(), []string{"t-a", "t-b"}; !slices.Equal(got, want) {
		t.Fatalf("enables = %v, want %v", got, want)
	}
}
