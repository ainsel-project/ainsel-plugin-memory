package dreamqueue

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

const (
	// StartTimeout is how long after the enable the driver waits for the invocation
	// before it records the run as failed-to-start and moves on.
	StartTimeout = 5 * time.Minute
	// HangTimeout is how long after an invocation started the driver waits for it to
	// end before it records the run as timed-out and moves on.
	HangTimeout = 60 * time.Minute
	// DriverTick is the driver's period.
	DriverTick = 30 * time.Second
)

// Queue states of a target.
const (
	StateIdle     = "idle"
	StateQueued   = "queued"
	StateStarting = "starting"
	StateDreaming = "dreaming"
)

var (
	// ErrDreamingOff refuses a run-now while dreaming is turned off.
	ErrDreamingOff = errors.New("dreamqueue: dreaming is off")
	// ErrNoDreamer refuses a run-now for a target no dreamer dreams for.
	ErrNoDreamer = errors.New("dreamqueue: the agent has no dreamer")
)

// Driver starts one dreamer at a time. It is the only code that enables a dreamer's
// cron trigger, and it enables it for a single minute: the trigger's schedule names the
// exact minute two minutes out, date included ("M H D Mon *"), and the trigger is
// disabled again as soon as the invocation it caused is seen (or after StartTimeout
// when none is).
//
// The date matters. The hub's cron emitter catches up every occurrence missed since the
// trigger's last fire (or its creation), one per tick, so a daily "M H * * *" on a
// days-old trigger would fire once per missed day. A dated schedule's previous
// occurrence is a year back, so there is nothing to catch up: it fires once, at that
// minute, and the invocation appears two to three minutes after the enable.
//
// All state lives in Q, so a restarted plugin resumes watching the recorded run. Tick,
// RunNowAll, RunNowOne and States are safe to call from different goroutines.
type Driver struct {
	Hub      setup.Hub
	Binds    *dream.Store
	Settings *settings.Store
	Q        *Store
	Now      func() time.Time

	mu sync.Mutex
	// skippedAt is when a due round was last skipped because the previous one was
	// unfinished, so the skipped round is not started late once it finishes. It is kept
	// in memory only: after a restart a skipped round can start late, once.
	skippedAt time.Time
	// skipMu guards skippedAt alone, so NextRoundAt can read it while Tick holds mu
	// across hub calls.
	skipMu sync.Mutex
}

// QueueState is one target as the queue sees it. Position is 1-based for a queued
// target and 0 otherwise; Since is when it entered that state (nil when idle);
// LastRun is its newest finished run.
type QueueState struct {
	Target   string     `json:"target"`
	State    string     `json:"state"`
	Position int        `json:"position"`
	Since    *time.Time `json:"since"`
	LastRun  *Run       `json:"lastRun"`
}

func (d *Driver) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// Run ticks at once and then every DriverTick until ctx ends.
func (d *Driver) Run(ctx context.Context) {
	t := time.NewTicker(DriverTick)
	defer t.Stop()
	for {
		if err := d.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Printf("dreamqueue: tick failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// liveBindings maps each target to its binding, leaving out bindings whose teardown has
// begun: those targets are torn down as far as the queue is concerned.
func (d *Driver) liveBindings(ctx context.Context) (map[string]dream.Binding, []dream.Binding, error) {
	all, err := d.Binds.All(ctx)
	if err != nil {
		return nil, nil, err
	}
	m := map[string]dream.Binding{}
	var live []dream.Binding
	for _, b := range all {
		if b.Drift == dream.DisablingDrift {
			continue
		}
		m[b.Target] = b
		live = append(live, b)
	}
	return m, live, nil
}

// groupSet is the plugin's groups as read this tick; known is false when the read failed.
type groupSet struct {
	ids   []string
	known bool
}

// outside reports whether the plugin is known not to act for the group.
func (g groupSet) outside(groupID string) bool { return g.known && !setup.Contains(g.ids, groupID) }

// inGroups keeps the bindings whose group the plugin may act for. The driver queues
// and starts only those, the same gate Converge applies: a trigger in a group the
// plugin lost cannot be enabled, and waiting on it would stall every other dreamer.
func inGroups(live []dream.Binding, groups []string) (map[string]dream.Binding, []dream.Binding) {
	m := map[string]dream.Binding{}
	var out []dream.Binding
	for _, b := range live {
		if setup.Contains(groups, b.GroupID) {
			m[b.Target] = b
			out = append(out, b)
		}
	}
	return m, out
}

// Tick is one step of the driver: retry an owed trigger disable, watch the current
// run, start a due round, and start the head of the queue when nothing is running.
// An owed disable that fails again ends the tick, so nothing new is enabled while a
// trigger may still be on — unless the trigger's binding is outside the plugin's
// groups: the plugin cannot act there, so that disable stays owed for when the group
// comes back and the tick goes on. When the plugin's groups cannot be read, the owed
// disables and the watch still run, and only the starts wait for a later tick.
func (d *Driver) Tick(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()

	cred, err := d.Hub.BackgroundCredential(ctx)
	if err != nil {
		return fmt.Errorf("dreamqueue: no background credential: %w", err)
	}
	ids, groupsErr := d.Hub.PluginGroups(ctx)
	groups := groupSet{ids: ids, known: groupsErr == nil}
	binds, live, err := d.liveBindings(ctx)
	if err != nil {
		return err
	}

	owed, err := d.Q.owedDisables(ctx)
	if err != nil {
		return err
	}
	for _, r := range owed {
		if err := d.disable(ctx, cred, r, binds, groups); err != nil {
			if groups.known {
				return err
			}
			// Nothing starts this tick anyway; the watch still runs.
			log.Printf("dreamqueue: %v", err)
		}
	}

	running, gaveUp, err := d.watch(ctx, cred, binds, groups, now)
	if err != nil {
		return err
	}
	if !groups.known {
		return fmt.Errorf("dreamqueue: cannot read the plugin's groups, nothing starts this tick: %w", groupsErr)
	}
	ours, oursLive := inGroups(live, ids)
	if err := d.pruneQueue(ctx, ours); err != nil {
		return err
	}

	s, err := d.Settings.Get(ctx)
	if err != nil {
		return err
	}
	if !s.DreamingOn {
		// A queue left from before turning off must neither resume nor hold up the
		// first round after turning back on.
		return d.Q.clearQueue(ctx)
	}
	if err := d.startDueRound(ctx, s, oursLive, now); err != nil {
		return err
	}
	// After giving up on a run (start or hang timeout, or a cancel) the next one waits a
	// tick, so a late fire of the trigger just disabled is not mistaken for the next
	// dreamer's.
	if running || gaveUp {
		return nil
	}
	return d.startHead(ctx, cred, ours, now)
}

// disable turns the run's trigger off and records that nothing is owed any more. A
// trigger that no longer belongs to the target's binding, or that the hub confirms
// gone, needs no disable. One whose binding is outside the plugin's groups cannot be
// disabled now: it stays owed, to be retried every tick until the group comes back,
// and the failure is logged rather than returned so it does not end the tick.
func (d *Driver) disable(ctx context.Context, cred string, r Run, binds map[string]dream.Binding, groups groupSet) error {
	off := false
	err := d.Hub.UpdateCronTrigger(ctx, cred, r.TriggerID, setup.CronTriggerUpdate{Enabled: &off})
	if err != nil {
		b, ok := binds[r.Target]
		obsolete := !ok || b.Dreamer != r.Dreamer || b.TriggerID != r.TriggerID
		if !obsolete && groups.outside(b.GroupID) {
			log.Printf("dreamqueue: cannot disable trigger %s of dreamer %s: the plugin may not act for group %q, the disable stays owed: %v",
				r.TriggerID, r.Dreamer, b.GroupID, err)
			return nil
		}
		if !obsolete {
			gone, gerr := setup.TriggerGone(ctx, d.Hub, cred, r.TriggerID, b.GroupID)
			obsolete = gerr == nil && gone
		}
		if !obsolete {
			return fmt.Errorf("dreamqueue: cannot disable trigger %s of dreamer %s: %w", r.TriggerID, r.Dreamer, err)
		}
		log.Printf("dreamqueue: trigger %s of dreamer %s is gone, nothing to disable", r.TriggerID, r.Dreamer)
	}
	return d.Q.clearTriggerEnabled(ctx, r.ID)
}

// watch moves the current run along. It reports whether a run is still starting or
// dreaming afterwards, and whether the driver gave up on it this tick (start or hang
// timeout, or the target torn down). A hub that cannot list the invocations does not
// hold the queue for ever, but it does not hand off early either: a run whose start
// the hub could not show may really be dreaming, so past StartTimeout its trigger is
// disabled and it is given until HangTimeout after the enable. Only a successful look
// that finds no invocation past StartTimeout records failed-to-start at once.
func (d *Driver) watch(ctx context.Context, cred string, binds map[string]dream.Binding, groups groupSet, now time.Time) (running, gaveUp bool, err error) {
	running, err = d.watchRun(ctx, cred, binds, groups, now, &gaveUp)
	return running, gaveUp, err
}

func (d *Driver) watchRun(ctx context.Context, cred string, binds map[string]dream.Binding, groups groupSet, now time.Time, gaveUp *bool) (bool, error) {
	r, err := d.Q.currentRun(ctx)
	if err != nil || r == nil {
		return false, err
	}

	if b, ok := binds[r.Target]; !ok || b.Dreamer != r.Dreamer {
		log.Printf("dreamqueue: %s was torn down while dreaming, run %d cancelled", r.Target, r.ID)
		if err := d.Q.finish(ctx, r.ID, OutcomeCancelled, now); err != nil {
			return false, err
		}
		*gaveUp = true
		if r.TriggerEnabled {
			return false, d.disable(ctx, cred, *r, binds, groups)
		}
		return false, nil
	}

	var inv *setup.Invocation
	if r.InvocationID == "" {
		inv, err = d.findInvocation(ctx, cred, *r)
		if err != nil {
			log.Printf("dreamqueue: cannot look for the invocation of dreamer %s for %s: %v", r.Dreamer, r.Target, err)
		} else if inv == nil {
			if err := d.Q.setLookupOK(ctx, r.ID, now); err != nil {
				return true, err
			}
			r.LookupOKAt = &now
		}
		if inv == nil {
			if now.Sub(r.RequestedAt) < StartTimeout {
				return true, nil
			}
			seenNotStarted := r.LookupOKAt != nil && r.LookupOKAt.Sub(r.RequestedAt) >= StartTimeout
			if !seenNotStarted {
				// The hub could not show whether it started: turn the trigger off, but
				// hold the queue until HangTimeout after the enable.
				if r.TriggerEnabled {
					if err := d.disable(ctx, cred, *r, binds, groups); err != nil {
						return true, err
					}
				}
				if now.Sub(r.RequestedAt) < HangTimeout {
					return true, nil
				}
				log.Printf("dreamqueue: could not tell whether dreamer %s for %s started, moving on after %s", r.Dreamer, r.Target, HangTimeout)
				*gaveUp = true
				return false, d.Q.finish(ctx, r.ID, OutcomeTimedOut, now)
			}
			if r.TriggerEnabled {
				if err := d.disable(ctx, cred, *r, binds, groups); err != nil {
					return true, err
				}
			}
			log.Printf("dreamqueue: dreamer %s for %s did not start within %s", r.Dreamer, r.Target, StartTimeout)
			*gaveUp = true
			return false, d.Q.finish(ctx, r.ID, OutcomeFailedToStart, now)
		}
		start := inv.StartTime.UTC()
		if err := d.Q.setInvocation(ctx, r.ID, inv.ID, inv.EventID, start); err != nil {
			return true, err
		}
		r.InvocationID, r.EventID, r.StartedAt = inv.ID, inv.EventID, &start
		if err := d.disable(ctx, cred, *r, binds, groups); err != nil {
			return true, err
		}
	} else {
		invs, err := d.Hub.ListInvocations(ctx, cred, r.Dreamer, *r.StartedAt)
		if err != nil {
			log.Printf("dreamqueue: cannot read invocation %s of dreamer %s for %s: %v", r.InvocationID, r.Dreamer, r.Target, err)
		}
		for i := range invs {
			if invs[i].ID == r.InvocationID {
				inv = &invs[i]
				break
			}
		}
	}

	if inv != nil && inv.Terminal() {
		ended := now
		if inv.EndTime != nil {
			ended = inv.EndTime.UTC()
		}
		return false, d.Q.finish(ctx, r.ID, outcomeOf(inv.Status), ended)
	}
	if now.Sub(*r.StartedAt) >= HangTimeout {
		log.Printf("dreamqueue: invocation %s of dreamer %s for %s still not ended after %s, moving on",
			r.InvocationID, r.Dreamer, r.Target, HangTimeout)
		*gaveUp = true
		return false, d.Q.finish(ctx, r.ID, OutcomeTimedOut, now)
	}
	return true, nil
}

// findInvocation is the run's invocation: the dreamer's earliest one that started no
// earlier than a minute before the enable and that no other run claimed.
func (d *Driver) findInvocation(ctx context.Context, cred string, r Run) (*setup.Invocation, error) {
	cutoff := r.RequestedAt.Add(-time.Minute)
	invs, err := d.Hub.ListInvocations(ctx, cred, r.Dreamer, cutoff)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(invs, func(i, j int) bool { return invs[i].StartTime.Before(invs[j].StartTime) })
	for i := range invs {
		if invs[i].StartTime.Before(cutoff) {
			continue
		}
		used, err := d.Q.invocationUsed(ctx, invs[i].ID)
		if err != nil {
			return nil, err
		}
		if !used {
			return &invs[i], nil
		}
	}
	return nil, nil
}

func outcomeOf(status string) string {
	switch status {
	case "success":
		return OutcomeDone
	case "timeout":
		return OutcomeTimedOut
	default:
		return OutcomeFailed
	}
}

// pruneQueue takes off the queue every target not in binds: torn down, or filed in a
// group the plugin may not act for.
func (d *Driver) pruneQueue(ctx context.Context, binds map[string]dream.Binding) error {
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, ok := binds[e.Target]; ok {
			continue
		}
		log.Printf("dreamqueue: %s was torn down or is outside the plugin's groups, removed from the queue", e.Target)
		if err := d.Q.dequeue(ctx, e.Target); err != nil {
			return err
		}
	}
	return nil
}

// nextRound is the next scheduled round after the newest scheduled round, the last
// settings change and the last skipped round, whichever is latest. Zero means none is due.
func (d *Driver) nextRound(ctx context.Context, s settings.Settings) (time.Time, error) {
	base, err := d.Q.lastScheduledRoundStart(ctx)
	if err != nil {
		return time.Time{}, err
	}
	d.skipMu.Lock()
	skipped := d.skippedAt
	d.skipMu.Unlock()
	for _, t := range []time.Time{s.UpdatedAt, skipped} {
		if t.After(base) {
			base = t
		}
	}
	return settings.NextRoundAt(s, base), nil
}

// startDueRound queues every target when a scheduled round is due, unless the
// previous round still has a target queued or running: then the round is skipped. A
// run or a queued target that belongs to no round (a run-now for one agent outside a
// round) is not an unfinished round: the round starts and queues behind it, without
// the target dreaming right now, and the one-at-a-time rule still holds because
// nothing starts while a run is open.
func (d *Driver) startDueRound(ctx context.Context, s settings.Settings, live []dream.Binding, now time.Time) error {
	next, err := d.nextRound(ctx, s)
	if err != nil || next.IsZero() || now.Before(next) {
		return err
	}
	cur, err := d.Q.currentRun(ctx)
	if err != nil {
		return err
	}
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return err
	}
	if activeRound(cur, entries) != 0 {
		log.Printf("dreamqueue: round due at %s skipped: the previous round is unfinished", next.Format(time.RFC3339))
		d.skipMu.Lock()
		d.skippedAt = now
		d.skipMu.Unlock()
		return nil
	}
	order, err := d.roundOrder(ctx, live)
	if err != nil {
		return err
	}
	if cur != nil {
		order = slices.DeleteFunc(order, func(t string) bool { return t == cur.Target })
	}
	id, err := d.Q.addRound(ctx, now, ReasonSchedule)
	if err != nil {
		return err
	}
	log.Printf("dreamqueue: round %d started with %d targets", id, len(order))
	return d.Q.enqueue(ctx, order, id, now)
}

// roundOrder is the targets least-recently-dreamed first: a target with no completed
// dream comes first, ties go by target id.
func (d *Driver) roundOrder(ctx context.Context, live []dream.Binding) ([]string, error) {
	last, err := d.Q.lastDone(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, len(live))
	for _, b := range live {
		targets = append(targets, b.Target)
	}
	sort.Slice(targets, func(i, j int) bool {
		a, aok := last[targets[i]]
		b, bok := last[targets[j]]
		if aok != bok {
			return !aok
		}
		if !a.Equal(b) {
			return a.Before(b)
		}
		return targets[i] < targets[j]
	})
	return targets, nil
}

// startHead starts the first queued target whose dreamer has a trigger. A target
// whose trigger is being re-created keeps its place for a later tick. binds holds
// only the bindings the plugin may act for.
func (d *Driver) startHead(ctx context.Context, cred string, binds map[string]dream.Binding, now time.Time) error {
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		b, ok := binds[e.Target]
		if !ok || b.TriggerID == "" {
			continue
		}
		return d.start(ctx, cred, b, e.RoundID, now)
	}
	return nil
}

// startSchedule is the cron schedule naming exactly the minute two minutes after now,
// date included, in UTC: "M H D Mon *". Day-of-week is "*", so the match is on the date.
func startSchedule(now time.Time) string {
	at := now.UTC().Add(2 * time.Minute).Truncate(time.Minute)
	return fmt.Sprintf("%d %d %d %d *", at.Minute(), at.Hour(), at.Day(), int(at.Month()))
}

// start records the run, then enables the dreamer's trigger for the dated minute two
// minutes out. The run is written first, so an enable the hub applied is never
// untracked. A PUT the hub rejected outright (400, 403, 404: setup.Rejected) did not
// enable anything, so the run is recorded failed-to-start at once with nothing owed.
// Any other failure leaves the run open with its trigger marked enabled: a 5xx after
// commit or a timeout may hide an enable that landed, so the run is watched like any
// other — an invocation that appears is claimed, and without one StartTimeout disables
// the trigger before recording failed-to-start.
func (d *Driver) start(ctx context.Context, cred string, b dream.Binding, roundID int64, now time.Time) error {
	schedule := startSchedule(now)
	id, err := d.Q.startRun(ctx, Run{RoundID: roundID, Target: b.Target, Dreamer: b.Dreamer, TriggerID: b.TriggerID, RequestedAt: now})
	if err != nil {
		return err
	}
	on := true
	if err := d.Hub.UpdateCronTrigger(ctx, cred, b.TriggerID, setup.CronTriggerUpdate{Schedule: &schedule, Enabled: &on}); err != nil {
		if setup.Rejected(err) {
			log.Printf("dreamqueue: the hub refused to enable trigger %s of dreamer %s for %s, recorded failed-to-start: %v",
				b.TriggerID, b.Dreamer, b.Target, err)
			if err := d.Q.clearTriggerEnabled(ctx, id); err != nil {
				return err
			}
			return d.Q.finish(ctx, id, OutcomeFailedToStart, now)
		}
		return fmt.Errorf("dreamqueue: cannot enable trigger %s of dreamer %s for %s: %w", b.TriggerID, b.Dreamer, b.Target, err)
	}
	log.Printf("dreamqueue: dreaming for %s: trigger %s enabled for %q", b.Target, b.TriggerID, schedule)
	return nil
}

// activeRound is the round of the current run or of a queued target, the highest when
// they differ; 0 when nothing is running or queued in a round.
func activeRound(cur *Run, entries []entry) int64 {
	var id int64
	if cur != nil {
		id = cur.RoundID
	}
	for _, e := range entries {
		if e.RoundID > id {
			id = e.RoundID
		}
	}
	return id
}

// RunNowAll starts a round now. When one is running, it queues only the targets not yet
// dreamed, queued or dreaming in that round.
func (d *Driver) RunNowAll(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	s, err := d.Settings.Get(ctx)
	if err != nil {
		return err
	}
	if !s.DreamingOn {
		return ErrDreamingOff
	}
	groups, err := d.Hub.PluginGroups(ctx)
	if err != nil {
		return fmt.Errorf("dreamqueue: cannot read the plugin's groups: %w", err)
	}
	_, all, err := d.liveBindings(ctx)
	if err != nil {
		return err
	}
	binds, live := inGroups(all, groups)
	if err := d.pruneQueue(ctx, binds); err != nil {
		return err
	}
	cur, err := d.Q.currentRun(ctx)
	if err != nil {
		return err
	}
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return err
	}
	order, err := d.roundOrder(ctx, live)
	if err != nil {
		return err
	}

	roundID := activeRound(cur, entries)
	skip := map[string]bool{}
	if cur != nil {
		skip[cur.Target] = true
	}
	for _, e := range entries {
		skip[e.Target] = true
	}
	if roundID != 0 {
		done, err := d.Q.roundTargets(ctx, roundID)
		if err != nil {
			return err
		}
		for t := range done {
			skip[t] = true
		}
	} else if roundID, err = d.Q.addRound(ctx, now, ReasonRunNow); err != nil {
		return err
	}
	rest := order[:0:0]
	for _, t := range order {
		if !skip[t] {
			rest = append(rest, t)
		}
	}
	return d.Q.enqueue(ctx, rest, roundID, now)
}

// RunNowOne puts the target at the head of the queue, right after the current dream.
// A target already dreaming is left as it is.
func (d *Driver) RunNowOne(ctx context.Context, target string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	s, err := d.Settings.Get(ctx)
	if err != nil {
		return err
	}
	if !s.DreamingOn {
		return ErrDreamingOff
	}
	binds, _, err := d.liveBindings(ctx)
	if err != nil {
		return err
	}
	if _, ok := binds[target]; !ok {
		return ErrNoDreamer
	}
	cur, err := d.Q.currentRun(ctx)
	if err != nil {
		return err
	}
	if cur != nil && cur.Target == target {
		return nil
	}
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return err
	}
	return d.Q.putFirst(ctx, target, activeRound(cur, entries), now)
}

// States is every live target's place in the queue, in binding order. It reads only
// the database and does not take the driver's lock, so a slow hub inside Tick never
// holds up a status read.
func (d *Driver) States(ctx context.Context) ([]QueueState, error) {
	_, live, err := d.liveBindings(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := d.Q.queue(ctx)
	if err != nil {
		return nil, err
	}
	cur, err := d.Q.currentRun(ctx)
	if err != nil {
		return nil, err
	}
	last, err := d.Q.lastFinished(ctx)
	if err != nil {
		return nil, err
	}
	pos := map[string]int{}
	since := map[string]time.Time{}
	for i, e := range entries {
		pos[e.Target] = i + 1
		since[e.Target] = e.EnqueuedAt
	}
	out := make([]QueueState, 0, len(live))
	for _, b := range live {
		st := QueueState{Target: b.Target, State: StateIdle}
		switch {
		case cur != nil && cur.Target == b.Target && cur.InvocationID == "":
			at := cur.RequestedAt
			st.State, st.Since = StateStarting, &at
		case cur != nil && cur.Target == b.Target:
			at := *cur.StartedAt
			st.State, st.Since = StateDreaming, &at
		case pos[b.Target] > 0:
			at := since[b.Target]
			st.State, st.Position, st.Since = StateQueued, pos[b.Target], &at
		}
		if r, ok := last[b.Target]; ok {
			st.LastRun = &r
		}
		out = append(out, st)
	}
	return out, nil
}

// NextRoundAt is when the next scheduled round is due; zero while dreaming is off.
func (d *Driver) NextRoundAt(ctx context.Context) (time.Time, error) {
	s, err := d.Settings.Get(ctx)
	if err != nil || !s.DreamingOn {
		return time.Time{}, err
	}
	// No d.mu: Tick holds it across hub calls and a status read must not wait for them.
	return d.nextRound(ctx, s)
}
