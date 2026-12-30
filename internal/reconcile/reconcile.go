// Package reconcile keeps wired agents wired. The setup wizard attaches the plugin's
// MCP server row to an agent's image and grants the plugin's skill to the agent; this
// package puts both back when something takes them away — an image recreated from the
// registry, an edit that dropped a row, a hand-cleanup that went one row too far.
//
// It is the second half of why setup can promise a wiring that holds: a write made
// once decays the moment the resource it wrote is rewritten by someone else, and
// the platform has no notion of "this row belongs to plugin memory, keep it". The
// loop is that notion, kept here, on the plugin's side of the boundary.
//
// Everything it does is additive, and that is a rule, not a mood: the loop reads what
// an image carries and what an agent carries, and adds what the manifest registers. It
// never removes a row — a loop that removed could take away a row a newer apply has just
// added and this pass has not yet learned about. Removal belongs to the wizard, which
// knows who added what.
package reconcile

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// DefaultEvery is the loop's period. Ten minutes is a compromise between decay
// speed and load: the drift it catches is a human edit or a recreated image, both
// of which were true for hours before the loop existed, and a pass is a handful of
// hub reads per wired agent — cheap, but not free, and nothing waits on it.
const DefaultEvery = 10 * time.Minute

// FastEvery is the period while the plugin has more to do than keep wiring in place:
// with platform-wide memory on, a new agent should get memory within minutes, with
// dreaming on its dreamers should appear within minutes, and with a dream binding
// present a deleted target should not keep its dreamer for ten.
const FastEvery = 2 * time.Minute

// Loop is one re-apply loop: the hub to read and write, the install table to work
// from, and how often to look.
type Loop struct {
	Hub   setup.Hub
	Store *setup.Store
	// Binds is the dream bindings table. Nil switches the dreaming pass off.
	Binds *dream.Store
	// Box opens the dreaming key in the settings. Nil means no key can be opened: no
	// dreamer is created or re-keyed, and teardown still happens.
	Box *secret.Box
	// Settings is the platform-wide memory setting. Nil means memory_all is off.
	Settings *settings.Store
	// Mem and Act together switch the memory-count snapshots on: each pass lists every
	// wired agent's memories and records how many there are and how many were recalled
	// in the last 30 days. Either nil means no snapshots.
	Mem *mem0.Client
	Act *activity.Store
	// Now is the clock the snapshots are stamped and throttled by; nil is time.Now.
	Now func() time.Time
	// Kick, when it receives, runs a pass at once instead of waiting for the timer.
	Kick  <-chan struct{}
	Every time.Duration
}

// interval is the wait before the next pass: FastEvery while memory_all or dreaming is
// on or any dream binding exists, otherwise Every (DefaultEvery when unset). Failing to read
// either is not a reason to run faster, so it falls back to the slow period.
func (l Loop) interval(ctx context.Context) time.Duration {
	if l.Settings != nil {
		if s, err := l.Settings.Get(ctx); err == nil && (s.MemoryAll || s.DreamingOn) {
			return FastEvery
		}
	}
	if l.Binds != nil {
		if all, err := l.Binds.All(ctx); err == nil && len(all) > 0 {
			return FastEvery
		}
	}
	if l.Every > 0 {
		return l.Every
	}
	return DefaultEvery
}

// Run reconciles once at once — a pod that starts after a drift should not wait a
// period to correct it — and then on a timer, re-read after every pass, until ctx
// ends. A receive on Kick runs a pass at once. It returns when ctx is done; a pass
// that fails is logged and the next one comes anyway, because the whole point is that
// the state of the platform is not this loop's to remember.
func (l Loop) Run(ctx context.Context) {
	pass := func() {
		if err := l.Once(ctx); err != nil {
			log.Printf("reconcile: pass failed: %v", err)
		}
	}
	pass()

	timer := time.NewTimer(l.interval(ctx))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-l.Kick:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		pass()
		timer.Reset(l.interval(ctx))
	}
}

// Once makes one pass over every install row, as the plugin's own identity — there
// is no caller behind a timer, and the background credential is the identity the
// plugin was granted the group access for.
//
// A pass-level failure (no credential, no group list, no install table) comes back
// as an error: there is nothing to reconcile against. An individual install's
// failure is logged and the pass moves on — one agent's broken image must not stop
// the other nine from being kept.
//
// The agent list is read once for the pass and indexed by agent id: a skill grant is
// an agent fact, so the loop needs to know what each agent carries, and one list per
// pass is the same cost the wizard's plan pays rather than a read per row. Whether the
// hub has the skill row at all is read once for the pass the same way, so the loop's
// posture matches the plan's: with no skill row to assign, the skill half of the pass is
// skipped rather than attempted and 404'd on every wired agent, forever.
func (l Loop) Once(ctx context.Context) error {
	cred, err := l.Hub.BackgroundCredential(ctx)
	if err != nil {
		return err
	}
	groups, err := l.Hub.PluginGroups(ctx)
	if err != nil {
		return err
	}
	installs, err := l.Store.List(ctx)
	if err != nil {
		return err
	}

	agents, complete, err := l.Hub.ListAgentsComplete(ctx, cred)
	if err != nil {
		return err
	}
	l.autoWire(ctx, cred, agents, groups, installs)
	if l.Settings != nil {
		// Rows the auto-wire pass just wrote are reconciled in the same pass, against
		// an agent list that shows the grants it just made.
		before := len(installs)
		if installs, err = l.Store.List(ctx); err != nil {
			return err
		}
		if len(installs) != before {
			if agents, complete, err = l.Hub.ListAgentsComplete(ctx, cred); err != nil {
				return err
			}
		}
	}
	byID := make(map[string]setup.AgentState, len(agents))
	for _, a := range agents {
		byID[a.ID] = a
	}

	// "Unknown" is not "no": a hub that will not answer the question (an unapproved
	// skills:read) must not be read as permission to grant. Both answers skip the skill
	// half, and both are logged once for the pass rather than once per row — the image
	// half of the pass is unaffected either way.
	skillAvailable, err := l.Hub.SkillExists(ctx, cred, setup.SkillName)
	if err != nil {
		log.Printf("reconcile: cannot ask whether the hub has the %s skill, so no grant is attempted this pass: %v", setup.SkillName, err)
		skillAvailable = false
	} else if !skillAvailable {
		log.Printf("reconcile: the hub has no %s skill row, so no grant is attempted this pass", setup.SkillName)
	}

	images := map[string]setup.ImageState{}
	for _, in := range installs {
		if in.GroupID == "" || !setup.Contains(groups, in.GroupID) {
			// The plugin may not act for this group — the access was revoked after
			// the wiring was made. Skipping is the whole answer: writing anyway
			// would be acting for a group the admin has said it may not.
			log.Printf("reconcile: skipping %s: the plugin may not act for group %s", in.AgentID, in.GroupID)
			continue
		}
		if err := l.reconcileOne(ctx, cred, in, byID[in.AgentID], skillAvailable, images); err != nil {
			log.Printf("reconcile: %s: %v", in.AgentID, err)
		}
	}

	if complete {
		l.dropGoneRows(ctx, cred, installs, byID)
	}

	l.dreamPass(ctx, agents, images, groups)
	l.snapshotCounts(ctx, installs)
	return nil
}

// recallWindow is how far back a recall counts a memory as in use for the snapshot.
const recallWindow = 30 * 24 * time.Hour

// SnapshotEvery is the least time between two snapshots of one agent: the loop passes
// every two minutes, but a memory count only needs an hourly point.
const SnapshotEvery = time.Hour

// snapshotCounts records a memory-count snapshot for each wired agent whose last one is
// older than SnapshotEvery, from mem0's list-all (capped at mem0.MaxListAll) and the
// recall log, and prunes old snapshots once. An agent whose list fails is logged and
// skipped; the metrics read only these local rows, never mem0.
func (l Loop) snapshotCounts(ctx context.Context, installs []setup.Install) {
	if l.Mem == nil || l.Act == nil {
		return
	}
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	latest, err := l.Act.LatestCountTimes(ctx)
	if err != nil {
		log.Printf("reconcile: cannot read the last memory counts: %v", err)
		return
	}
	for _, in := range installs {
		if at, ok := latest[in.AgentID]; ok && now.Sub(at) < SnapshotEvery {
			continue
		}
		ms, err := l.Mem.List(ctx, in.AgentID, mem0.MaxListAll)
		if err != nil {
			log.Printf("reconcile: cannot count memories of %s: %v", in.AgentID, err)
			continue
		}
		ids := make([]string, len(ms))
		for i, m := range ms {
			ids[i] = m.ID
		}
		recalled, err := l.Act.RecalledSince(ctx, in.AgentID, ids, now.Add(-recallWindow))
		if err != nil {
			log.Printf("reconcile: cannot read recalls of %s: %v", in.AgentID, err)
			continue
		}
		if err := l.Act.RecordMemoryCount(ctx, in.AgentID, now, len(ms), recalled); err != nil {
			log.Printf("reconcile: cannot record the memory count of %s: %v", in.AgentID, err)
		}
	}
	if err := l.Act.PruneMemoryCounts(ctx, now); err != nil {
		log.Printf("reconcile: %v", err)
	}
}

// autoWire wires every eligible agent that has no install row yet, one Apply per agent
// so one failure leaves the others alone. It does nothing unless memory_all is on.
// Failures are logged, not stored: an agent without a row is simply tried again next
// pass. groups is the plugin's own groups, passed as the caller's, so the plan's caller-write check
// passes for exactly the groups the plugin may act for.
func (l Loop) autoWire(ctx context.Context, cred string, agents []setup.AgentState, groups []string, installs []setup.Install) {
	if l.Settings == nil {
		return
	}
	cfg, err := l.Settings.Get(ctx)
	if err != nil {
		log.Printf("reconcile: auto-wire: cannot read settings: %v", err)
		return
	}
	if !cfg.MemoryAll {
		return
	}

	wired := make(map[string]bool, len(installs))
	for _, in := range installs {
		wired[in.AgentID] = true
	}
	var unwired []setup.AgentState
	for _, a := range agents {
		if !wired[a.ID] {
			unwired = append(unwired, a)
		}
	}
	if len(unwired) == 0 {
		return
	}

	dreamers := map[string]bool{}
	if l.Binds != nil {
		bindings, err := l.Binds.All(ctx)
		if err != nil {
			log.Printf("reconcile: auto-wire: cannot list bindings: %v", err)
			return
		}
		for _, b := range bindings {
			dreamers[b.Dreamer] = true
		}
	}

	// Reasons that need no image come first: an agent ruled out by them, or in a group
	// the plugin may not act for, costs no image read. The rest get one image read per
	// distinct image, for the managed-by check. An agent whose image cannot be read
	// (gone mid-pass, or the hub failing) is skipped this pass.
	images := map[string]setup.ImageState{}
	unreadable := map[string]bool{}
	var readable []setup.AgentState
	for _, a := range unwired {
		if !setup.NeedsImage(a, dreamers, cfg.Excluded) || !setup.Contains(groups, a.GroupID) {
			continue
		}
		if unreadable[a.ImageID] {
			continue
		}
		if _, ok := images[a.ImageID]; !ok {
			img, err := l.Hub.GetImage(ctx, cred, a.ImageID)
			if err != nil {
				log.Printf("reconcile: auto-wire: skipping %s: cannot read image %s: %v", a.ID, a.ImageID, err)
				unreadable[a.ImageID] = true
				continue
			}
			images[a.ImageID] = img
		}
		readable = append(readable, a)
	}

	eligible, _ := setup.Eligibility(readable, images, dreamers, groups, cfg.Excluded)
	for _, a := range eligible {
		plan, outcomes, err := setup.Apply(ctx, l.Hub, l.Store, cred, setup.Input{AgentIDs: []string{a.ID}}, groups, false)
		if err != nil {
			log.Printf("reconcile: auto-wire: %s: %v", a.ID, err)
			continue
		}
		if len(plan.Ops) == 0 {
			// Wired already, by hand or by another plugin's image: nothing to write, but
			// the row is what keeps this agent out of the next pass's re-plan and puts it
			// in the console's table, where it can be excluded or removed.
			if err := setup.RecordAlreadyWired(ctx, l.Store, a); err != nil {
				log.Printf("reconcile: auto-wire: %s: %v", a.ID, err)
			} else {
				log.Printf("reconcile: auto-wire: %s was already wired; recorded its row", a.ID)
			}
			continue
		}
		for _, o := range outcomes {
			if o.Error != "" {
				log.Printf("reconcile: auto-wire: %s: %s", o.AgentID, o.Error)
			} else {
				log.Printf("reconcile: auto-wire: wired %s", o.AgentID)
			}
		}
	}
}

// dropGoneRows deletes the install row of an agent that is absent from a complete
// listing and confirmed gone (setup.AgentGone). Anything less than confirmed keeps the
// row: it is the only record of what was wired.
func (l Loop) dropGoneRows(ctx context.Context, cred string, installs []setup.Install, byID map[string]setup.AgentState) {
	for _, in := range installs {
		if _, ok := byID[in.AgentID]; ok {
			continue
		}
		gone, err := setup.AgentGone(ctx, l.Hub, cred, in.AgentID, in.GroupID)
		if err != nil {
			log.Printf("reconcile: %s: cannot tell whether the agent is gone, keeping the install row: %v", in.AgentID, err)
			continue
		}
		if !gone {
			continue
		}
		if err := l.Store.Delete(ctx, in.AgentID); err != nil {
			log.Printf("reconcile: %s: %v", in.AgentID, err)
			continue
		}
		log.Printf("reconcile: %s: the agent is gone, dropped its install row", in.AgentID)
	}
}

// reconcileOne checks one wired agent: what its image carries and what the agent itself
// carries, and puts back what the manifest registers and the image or the agent no longer
// has. Corrections are logged with what was put back, and what the pass had to say is kept
// on the row — the installs table is where an operator looks to see whether a wiring has
// been quietly decaying, so the row never shows an older answer than the last pass that
// could answer.
//
// Four cases, and the row is written differently in each:
//
//   - the hub refused the grant: the refusal is the row's drift, and the pass is stamped;
//   - the pass corrected something: the corrections are the row's drift, stamped;
//   - the pass verified everything it owed: the drift is empty — "looked, nothing moved";
//   - the pass could not run a check it owed (the image gone, the agent missing from the
//     list, the hub unable to answer): the row keeps what the last pass left on it, and
//     LastReconcile does not move, because a pass that could not look did not look.
//
// agent is the agent as the pass's list answered it; the zero AgentState means it was not
// in the list at all — deleted, or filed outside the groups the plugin may read — and then
// the skill half of the pass has nothing to check against. skillAvailable is the pass's
// answer to whether the hub has the skill row to assign at all. The image it reads is
// recorded in images for the dreaming pass.
func (l Loop) reconcileOne(ctx context.Context, cred string, in setup.Install, agent setup.AgentState, skillAvailable bool, images map[string]setup.ImageState) error {
	// A drift line written by the image-era grant can never be true again — the hub
	// stopped reading the list it names — so it comes off before this pass decides what
	// to put in its place. Every branch below carries the stripped line, including the
	// ones that write nothing else.
	stripped := setup.StripLegacySkillDrift(in.Drift)
	legacyStale := stripped != in.Drift
	in.Drift = stripped

	img, err := l.Hub.GetImage(ctx, cred, in.ImageID)
	if err != nil {
		if setup.IsNotFound(err) {
			// The image is gone. The row stays: it is the memory of what was wired,
			// and if the image comes back the next pass rewires it. Deleting rows on
			// a transient 404 would be the loop destroying the only record of a
			// wiring it cannot currently see.
			log.Printf("reconcile: %s: image %s is gone; keeping the install row", in.AgentID, in.ImageID)
			return l.saveStaleLegacyDrift(ctx, in, legacyStale)
		}
		return err
	}
	images[in.ImageID] = img

	var corrections []string
	var refusalErr error
	var refusal string
	skipped := false

	// A later hub failure must not erase writes that already landed in this
	// pass. Save their claims and what was corrected, but leave LastReconcile
	// untouched: this pass did not complete.
	savePartial := func() error {
		if len(corrections) == 0 && refusal == "" {
			return nil
		}
		notes := corrections
		if refusal != "" {
			notes = append([]string{refusal}, corrections...)
		}
		in.Drift = setup.JoinDrift(notes)
		return l.Store.Save(ctx, in)
	}

	if !setup.Contains(img.MCPServers, setup.MCPServerName) {
		merged := setup.Union(img.MCPServers, setup.MCPServerName)
		if err := l.Hub.UpdateImage(ctx, cred, in.ImageID, &merged); err != nil {
			return err
		}
		in.AddedMCPServer = true
		corrections = append(corrections, "re-attached "+setup.MCPServerName)
	}

	// The tool grant, on the agent and after the MCP row: the hub rejects a grant that
	// names a server the agent does not have. Unlike the skill it is owed by every row,
	// whoever made the wiring — a row whose agent may not call the tools is no wiring at
	// all, and rows written before the grant existed are exactly the agents that lack it.
	// The list sent is the pass's read plus ToolGrant: the hub replaces the whole list.
	// An agent missing from the list is skipped for the same reason as the skill below.
	if agent.ID == "" {
		skipped = true
	} else if !setup.HoldsGrant(agent.EnabledTools) {
		if err := l.Hub.SetAgentTools(ctx, cred, agent.ID, setup.Union(agent.EnabledTools, setup.ToolGrant)); err != nil {
			if !setup.IsRefusal(err) {
				if saveErr := savePartial(); saveErr != nil {
					return errors.Join(err, saveErr)
				}
				return err
			}
			refusalErr, refusal = err, setup.RefusalDrift(err)
		} else {
			in.AddedGrant = true
			corrections = append(corrections, "granted "+setup.ToolGrant)
		}
	}

	// The skill half, on the agent rather than the image. An agent absent from the
	// pass's list is not a correction to attempt: the loop cannot say what it carries,
	// and writing blind would be writing against a row it cannot verify. The row is kept
	// and the next pass looks again — the same posture as a gone image. And with no skill
	// row on the hub, or no way to ask, there is nothing this pass could grant.
	switch {
	case !in.AddedSkill:
		// Nothing owed: this wiring never claimed the grant.
	case !skillAvailable:
		// The hub cannot grant it, or will not say whether it can. Skipped, not clean.
		skipped = true
	case agent.ID == "":
		log.Printf("reconcile: %s: the agent is not in the hub's list, so its skill grant cannot be checked", in.AgentID)
		skipped = true
	case !setup.Contains(agent.Skills, setup.SkillName):
		// The id the pass read, not the one the row remembers: the read and the write
		// of a grant are about the same resource, and they should name it identically.
		if err := l.Hub.AssignSkill(ctx, cred, setup.SkillName, agent.ID); err != nil {
			if !setup.IsRefusal(err) {
				// A hub that is down, timing out, or broken is not a state of the
				// wiring, and the row must not read as one. The log gets it; the row
				// keeps what the last pass that could answer left on it.
				if saveErr := savePartial(); saveErr != nil {
					return errors.Join(err, saveErr)
				}
				return err
			}
			// A refusal is the state, and the row is the only place an operator sees it:
			// the alternative is a wiring that fails every pass in silence while the
			// table shows a correction from before the grant moved to the agent.
			if refusal == "" {
				refusalErr, refusal = err, setup.RefusalDrift(err)
			}
		} else {
			corrections = append(corrections, "re-granted the "+setup.SkillName+" skill")
		}
	}

	// The catalog from the image read, not a refresh: the loop's job is rows that
	// were removed, and a refresh per agent per pass is a hub listing every MCP
	// server of every wired agent for a case — a tool switched off — the wizard's
	// apply already handles when it matters.
	if want := setup.WantedEnabled(img.Tools, setup.AgentTools); len(want) > 0 {
		if err := l.Hub.SetImageTools(ctx, cred, in.ImageID, want); err != nil {
			if saveErr := savePartial(); saveErr != nil {
				return errors.Join(err, saveErr)
			}
			return err
		}
		corrections = append(corrections, "switched the memory tools back on")
	}

	// What the row says afterwards. A refusal leads: it is the thing the operator has to
	// act on, and it is what is failing even when the pass fixed something beside it.
	notes := corrections
	if refusal != "" {
		notes = append([]string{refusal}, corrections...)
	}
	// A refusal the row already carries, from a pass that could check it. This pass
	// could not, so it neither renews it nor drops it: dropping it would make a wiring
	// that is failing read as clean for as long as the agent stays out of the list.
	carried := ""
	if skipped && refusal == "" && setup.IsRefusalDrift(in.Drift) {
		carried = in.Drift
	}
	if len(notes) == 0 && skipped {
		// Nothing to report and nothing checked: the row keeps the last pass's answer,
		// the carried refusal among it, and LastReconcile does not move, because a pass
		// that could not look did not look.
		return l.saveStaleLegacyDrift(ctx, in, legacyStale)
	}
	if carried != "" {
		notes = append([]string{carried}, notes...)
	}

	now := time.Now().UTC()
	in.LastReconcile = &now
	in.Drift = setup.JoinDrift(notes)
	if err := l.Store.Save(ctx, in); err != nil {
		return err
	}
	if refusalErr != nil {
		// The row carries the refusal now; the pass still reports it, so the log line
		// an operator greps for has the hub's own words in it.
		return refusalErr
	}
	return nil
}

// saveStaleLegacyDrift writes the row when the only thing a pass that skipped a check
// can honestly do is drop a drift line no version of this plugin can produce any more.
// It does not stamp LastReconcile: a pass that could not look did not look.
func (l Loop) saveStaleLegacyDrift(ctx context.Context, in setup.Install, stale bool) error {
	if !stale {
		return nil
	}
	return l.Store.Save(ctx, in)
}

// dreamPass converges the dreamers on the dreaming setting (setup.Converge), on the
// background credential, from the pass's one agent list (so it only runs when that list
// was read: a failed list is "could not check" and Once never gets here). images is what
// the install half of the pass read, keyed by image id; an image it could not read is
// simply absent, which Eligibility reads as not managed elsewhere, so a failed read never
// tears a dreamer down.
//
// The pass needs the settings to know whether dreaming is on: with no settings store, or
// one it cannot read, it does nothing rather than read that as "off". Settings that name
// no provider while bindings exist are per-agent dreaming's (#33), not yet adopted: the
// pass adopts them first (setup.AdoptBindings) and, if that fails, converges nothing.
func (l Loop) dreamPass(ctx context.Context, agents []setup.AgentState, images map[string]setup.ImageState, groups []string) {
	if l.Binds == nil || l.Settings == nil {
		return
	}
	s, err := l.Settings.Get(ctx)
	if err != nil {
		log.Printf("reconcile: dreaming: cannot read settings: %v", err)
		return
	}
	if s.Provider == "" {
		if err := setup.AdoptBindings(ctx, l.Hub, l.Binds, l.Settings); err != nil {
			log.Printf("reconcile: dreaming: the per-agent dreamers are not adopted yet, so nothing is converged this pass: %v", err)
			l.resumeDisabling(ctx, groups)
			return
		}
		if s, err = l.Settings.Get(ctx); err != nil {
			log.Printf("reconcile: dreaming: cannot read settings: %v", err)
			return
		}
	}
	for _, o := range setup.Converge(ctx, l.Hub, l.Binds, l.Store, l.Box, s, agents, images, groups) {
		if o.Message == "" {
			log.Printf("reconcile: dreaming: %s: %s", o.AgentID, o.Status)
		} else {
			log.Printf("reconcile: dreaming: %s: %s: %s", o.AgentID, o.Status, o.Message)
		}
	}
}

// resumeDisabling finishes the teardowns already begun (bindings marked disabling) when
// the pass converges nothing else: a teardown is a decision made, and waiting for
// adoption must not leave a half-removed dreamer. Groups the plugin may not act for are
// skipped, as everywhere.
func (l Loop) resumeDisabling(ctx context.Context, groups []string) {
	all, err := l.Binds.All(ctx)
	if err != nil {
		log.Printf("reconcile: dreaming: cannot list bindings: %v", err)
		return
	}
	for _, b := range all {
		if b.Drift != dream.DisablingDrift || !setup.Contains(groups, b.GroupID) {
			continue
		}
		if err := setup.DisableDreaming(ctx, l.Hub, l.Binds, b.Target); err != nil {
			log.Printf("reconcile: dreaming: %s: turning dreaming off: %v", b.Target, err)
		} else {
			log.Printf("reconcile: dreaming: %s: removed", b.Target)
		}
	}
}
