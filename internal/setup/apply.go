package setup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// IsNotFound says whether an error means "that resource is not there" — the hub's
// own 404, or a test fake's stand-in for it. A gone image is a fact setup and the
// reconcile loop handle (a remove of a wiring whose image was deleted has nothing to
// revert); every other hub error is a failure to report.
type notFound interface{ NotFound() bool }

func IsNotFound(err error) bool {
	var nf notFound
	if errors.As(err, &nf) {
		return nf.NotFound()
	}
	var status *hubpkg.StatusError
	return errors.As(err, &status) && status.Code == 404
}

// refusal is a fake hub's way of saying "the hub answered this by status, and the
// status was a refusal", so a test needs no HTTP server to say it.
type refusal interface{ Refusal() (int, bool) }

// RefusalStatus is the 401 or 403 behind an error, or 0 when it is not a refusal.
func RefusalStatus(err error) int {
	var rf refusal
	if errors.As(err, &rf) {
		if code, ok := rf.Refusal(); ok {
			return code
		}
	}
	var status *hubpkg.StatusError
	if errors.As(err, &status) && (status.Code == 401 || status.Code == 403) {
		return status.Code
	}
	return 0
}

// Rejected says whether the hub answered a write with a status that means the write
// was not applied and will not be on a retry: 400 (invalid), 403 (not allowed) or 404
// (no such resource). A 5xx, a timeout or a transport error says neither.
func Rejected(err error) bool {
	if err == nil {
		return false
	}
	if IsNotFound(err) || RefusalStatus(err) == 403 {
		return true
	}
	var coded interface{ StatusCode() int }
	if errors.As(err, &coded) && coded.StatusCode() == 400 {
		return true
	}
	var status *hubpkg.StatusError
	return errors.As(err, &status) && status.Code == 400
}

// IsRefusal says whether the hub refused a call outright: the 403 of a permission the
// plugin does not hold, or the 401 of a credential it will not take. The distinction
// the installs table rests on: a refusal is a durable fact the operator has to act
// on, while a hub that is down, timing out, or failing with a 5xx says nothing about
// the state of the wiring and must not be recorded as if it did.
func IsRefusal(err error) bool { return RefusalStatus(err) != 0 }

// ErrNotInstalled says this plugin has no install row for the agent — the answer to
// a repair or a remove for an agent it never wired. It is an answer, not a failure
// of the store.
var ErrNotInstalled = errors.New("setup: no install for this agent")

// BlockedError is a plan that refused: the apply wrote nothing, and these are the
// reasons. The route hands them to the console as the 400's message, because the
// operator has to see which of the picked agents refused and why — "blocked" alone
// is not an answer.
type BlockedError struct {
	Blocking []string
}

func (e *BlockedError) Error() string {
	out := "setup: blocked"
	for _, b := range e.Blocking {
		out += "; " + b
	}
	return out
}

// Outcome is what became of one picked agent: the ops it actually performed (empty
// for an agent that was already wired), and the error if its write failed. One
// agent's failure stops that agent and not the batch — a half-applied five-agent
// wizard is recoverable agent by agent, while a batch that died on the second has
// left the first two wired with no record of where it stopped.
type Outcome struct {
	AgentID string `json:"agentId"`
	Applied []Op   `json:"applied"`
	Error   string `json:"error,omitempty"`
}

// BuildSnapshot reads everything Plan needs, as the given credential sees it. The
// apply calls it immediately before planning — the preview's snapshot may be
// minutes old, and minutes is long enough for someone to have deleted an image.
//
// ImageAgentCount counts across every agent the caller may read, not just the ones
// asked about: "this image is shared" is a fact about the instance, and the picked
// agents alone would understate it.
//
// callerIsAdmin says the caller is a site administrator — the hub grants admins write
// in every group, so the plan's caller-write check is skipped for them and their
// role list is irrelevant.
//
// The skill row's existence is read once here too: a skill the hub has not registered
// cannot be assigned, and the plan must not preview a write the hub will refuse.
func BuildSnapshot(ctx context.Context, hub Hub, credential string, agentIDs []string, callerGroups []string, callerIsAdmin bool) (Snapshot, error) {
	agents, err := hub.ListAgents(ctx, credential)
	if err != nil {
		return Snapshot{}, err
	}

	snap := Snapshot{
		Agents:          make(map[string]AgentState),
		Images:          make(map[string]ImageState),
		ImageAgentCount: make(map[string]int),
		CallerGroups:    callerGroups,
		CallerIsAdmin:   callerIsAdmin,
	}

	picked := make(map[string]bool, len(agentIDs))
	for _, id := range agentIDs {
		picked[id] = true
	}
	for _, a := range agents {
		if a.ImageID != "" {
			snap.ImageAgentCount[a.ImageID]++
		}
		if picked[a.ID] {
			snap.Agents[a.ID] = a
		}
	}

	// Read each distinct image once: agents on one image are the common case, and a
	// plan over three agents sharing it is one read, not three.
	for _, a := range snap.Agents {
		if a.ImageID == "" {
			continue
		}
		if _, done := snap.Images[a.ImageID]; done {
			continue
		}
		img, err := hub.GetImage(ctx, credential, a.ImageID)
		if err != nil {
			// A plan reads; an image that is not there is a fact the plan reports
			// (its agent blocks), not a reason to fail the whole read.
			if IsNotFound(err) {
				continue
			}
			return Snapshot{}, err
		}
		snap.Images[a.ImageID] = img
	}

	groups, err := hub.PluginGroups(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	snap.PluginGroups = groups

	// Whether the hub has the skill row at all. A failure to ask is a failure of the
	// read, not a "no": the plan would otherwise preview a wiring with no skill and
	// call it complete, which is the silent failure this check exists to prevent.
	available, err := hub.SkillExists(ctx, credential, SkillName)
	if err != nil {
		return Snapshot{}, err
	}
	snap.SkillAvailable = available
	return snap, nil
}

// Apply wires the picked agents: it re-reads, plans with the very function the
// preview used, and performs exactly the ops that plan named. A blocked plan writes
// nothing at all — not even for the agents that were not the problem — so the
// operator fixes the block and presses the button again, rather than wondering
// which subset went in.
func Apply(ctx context.Context, hub Hub, store *Store, credential string, in Input, callerGroups []string, callerIsAdmin bool) (Result, []Outcome, error) {
	snap, err := BuildSnapshot(ctx, hub, credential, in.AgentIDs, callerGroups, callerIsAdmin)
	if err != nil {
		return Result{}, nil, err
	}
	plan := Plan(in, snap)
	if !plan.Allowed() {
		return plan, nil, &BlockedError{Blocking: plan.Verdict.Blocking}
	}

	// Ops by agent, in the order they were picked: one agent's writes belong
	// together, and the outcomes read back in the order the operator asked.
	var order []string
	opsByAgent := make(map[string][]Op)
	for _, op := range plan.Ops {
		if _, seen := opsByAgent[op.AgentID]; !seen {
			order = append(order, op.AgentID)
		}
		opsByAgent[op.AgentID] = append(opsByAgent[op.AgentID], op)
	}

	outcomes := make([]Outcome, 0, len(order))
	for _, id := range order {
		ops := opsByAgent[id]
		out := Outcome{AgentID: id, Applied: ops}
		if err := applyAgent(ctx, hub, store, credential, snap, id, ops); err != nil {
			out.Error = err.Error()
			out.Applied = nil
			log.Printf("setup: applying %s failed: %v", id, err)
		}
		outcomes = append(outcomes, out)
	}
	return plan, outcomes, nil
}

// applyAgent performs one agent's ops: the image writes first, in the order the rows
// depend on — the image is updated so the refresh that follows can see the tools of a
// server that was just attached, and the catalog is written last because it is the only
// step that needs the refresh's answer. The skill assignment is an agent write, not an
// image one, so it has no ordering with the image's rows; it goes before the install row
// is recorded, because a row must never claim a grant that did not land. It does not
// cancel the row: the writes that did land still need someone to remember them.
func applyAgent(ctx context.Context, hub Hub, store *Store, credential string, snap Snapshot, agentID string, ops []Op) error {
	agent := snap.Agents[agentID]
	img := snap.Images[agent.ImageID]

	var (
		newMCP     *[]string
		addedMCP   bool
		askedGrant bool
		askedSkill bool
	)
	for _, op := range ops {
		switch op.Kind {
		case "mcpServer":
			if newMCP == nil {
				merged := Union(img.MCPServers, MCPServerName)
				newMCP = &merged
				addedMCP = true
			}
		case "grant":
			askedGrant = true
		case "skill":
			askedSkill = true
		}
	}

	if newMCP != nil {
		if err := hub.UpdateImage(ctx, credential, img.ID, newMCP); err != nil {
			return err
		}
		img.MCPServers = *newMCP
	}

	// The refresh fills the catalog — including, hopefully, the tools of the server
	// just attached. Its warnings are not this plugin's to act on: the warning for
	// plugin-memory itself is expected (the plugin's own MCP endpoint answers to a
	// minted credential, not to an anonymous list), and any other warning belongs to
	// a server setup did not touch. A refresh that failed outright leaves the tools
	// as they were read — the wiring above has landed, and the tools ride on the
	// MCP row whether the catalog knows them or not.
	catalog := img.Tools
	if refreshed, _, err := hub.RefreshImageTools(ctx, credential, img.ID); err == nil {
		catalog = refreshed
	}

	// Enable the three tools the plan found listed and switched off. The whole
	// catalog goes back with only those flags changed: the hub replaces the list
	// with the body, so a tool dropped from the body is a tool removed from the
	// image — the one way this write could destroy something it was not asked to
	// touch, and the reason this is a restatement and not a patch.
	if want := WantedEnabled(catalog, AgentTools); len(want) > 0 {
		if err := hub.SetImageTools(ctx, credential, img.ID, want); err != nil {
			return err
		}
	}

	// The tool grant, after the image writes: the hub rejects an enabledTools entry that
	// names an MCP server the agent does not have, so the row has to be on the image first.
	// The list sent is the one the snapshot read plus ToolGrant; the hub replaces the
	// list with the body, so nothing else in it may be dropped.
	addedGrant := false
	if askedGrant {
		if err := hub.SetAgentTools(ctx, credential, agent.ID, Union(agent.EnabledTools, ToolGrant)); err != nil {
			return recordFailedApply(ctx, store, agent, img.ID, addedMCP, false, err)
		}
		addedGrant = true
	}

	// The skill grant, addressed by the agent's resource id — never its display name.
	// The hub's assignment is idempotent, so an agent that somehow already holds the
	// skill is not a failure; the plan only asks when the read said it did not.
	if askedSkill {
		if err := hub.AssignSkill(ctx, credential, SkillName, agent.ID); err != nil {
			return recordFailedApply(ctx, store, agent, img.ID, addedMCP, addedGrant, err)
		}
	}

	// A wiring that landed says the row is settled: whatever an earlier pass was
	// complaining about, this apply just re-read the agent and the image and wrote what
	// was missing.
	settled := ""
	return recordInstall(ctx, store, agent, img.ID, addedMCP, addedGrant, askedSkill, &settled)
}

// recordFailedApply records what an apply that failed part-way did land, then returns the
// failure. The image writes and possibly the tool grant landed. If this apply is the one
// that claimed the MCP server or the grant, the row has to say so before the error is
// returned: it is the only record of who put them there, and without it no later remove
// could take them back. It claims no write that did not land — a row that claimed one
// would be the lie this ordering exists to prevent. With nothing claimed, no row is
// written: a wiring that added nothing of its own has nothing for a remove to undo, and
// the installs table is not the place to record an agent nothing was wired.
//
// A refusal is the exception worth a row of its own. The request error the route answers
// with is gone as soon as the page reloads; the row is what the operator still has when
// they come back, and Repair — the recovery path for a wiring whose grant never landed —
// is on the same page as the row.
func recordFailedApply(ctx context.Context, store *Store, agent AgentState, imageID string, addedMCP, addedGrant bool, err error) error {
	claimed := addedMCP || addedGrant
	refusal := RefusalDrift(err)
	if !claimed && refusal == "" {
		return err
	}
	existing, getErr := store.Get(ctx, agent.ID)
	if getErr != nil {
		return errors.Join(err, getErr)
	}
	// With nothing claimed and no row already there, a refusal still gets no row: the
	// rule above stands, and the route's error is the whole report.
	if claimed || existing.AgentID != "" {
		if recErr := recordInstall(ctx, store, agent, imageID, addedMCP, addedGrant, false, &refusal); recErr != nil {
			return errors.Join(err, recErr)
		}
	}
	return err
}

// WantedEnabled (the re-apply loop uses it too) returns the whole catalog with the given plugin tools switched
// on, when any of them is listed and off. Nil means there is nothing to write: a
// catalog that already has them, or does not list them at all, is left untouched —
// setup never disables a tool, so an unchanged catalog is never restated.
//
// The answer is the whole catalog, not just the changed entries: the hub replaces
// the image's tools with the body, so a tool left out of the body is a tool removed
// from the image.
func WantedEnabled(tools []ImageTool, names []string) []ImageTool {
	needed := false
	for _, t := range tools {
		if !t.Enabled && isPluginTool(t.Name, names) {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	out := make([]ImageTool, 0, len(tools))
	for _, t := range tools {
		if !t.Enabled && isPluginTool(t.Name, names) {
			t.Enabled = true
		}
		out = append(out, t)
	}
	return out
}

// isPluginTool recognises one of the given tool names (AgentTools, or AgentTools plus
// DreamTools) under either spelling a catalog may use: bare, or wrapped in the MCP
// server's prefix.
func isPluginTool(name string, names []string) bool {
	for _, n := range names {
		if name == n || name == toolCatalogPrefix()+n {
			return true
		}
	}
	return false
}

// recordInstall writes the install row, merging the added-flags with any row that
// was there: a row that already added the MCP server keeps that fact through a
// re-apply that adds the skill, because "who put this row where it lives" is the
// question Remove will ask, and a re-apply that forgot the answer would let Remove
// take back a hand-wiring it never made.
//
// Each flag says only that its write landed — never more than that. A grant the hub
// refused records the server it did add and the skill it did not.
//
// drift is what the row's Drift becomes, and nil leaves it as the row had it: a
// refused apply names the refusal, a completed one says the wiring is settled.
func recordInstall(ctx context.Context, store *Store, agent AgentState, imageID string, addedMCP, addedGrant, addedSkill bool, drift *string) error {
	existing, err := store.Get(ctx, agent.ID)
	if err != nil {
		return err
	}
	in := Install{
		AgentID:        agent.ID,
		AgentName:      agent.Name,
		GroupID:        agent.GroupID,
		ImageID:        imageID,
		AddedMCPServer: existing.AddedMCPServer || addedMCP,
		AddedSkill:     existing.AddedSkill || addedSkill,
		AddedGrant:     existing.AddedGrant || addedGrant,
		WiredAt:        existing.WiredAt,
		LastReconcile:  existing.LastReconcile,
		Drift:          existing.Drift,
	}
	if drift != nil {
		in.Drift = StripLegacySkillDrift(*drift)
	}
	if in.WiredAt.IsZero() {
		in.WiredAt = time.Now().UTC()
	}
	return store.Save(ctx, in)
}

// RecordAlreadyWired writes the install row for an agent whose allowed plan had nothing
// to do: its image already carries the MCP server and it already holds the skill. The
// row claims neither — this plugin added nothing a remove could take back — but it
// records that the agent is wired, so the loop keeps it, the auto-wire pass stops
// re-planning it, and the console lists it where Exclude and Remove are offered.
func RecordAlreadyWired(ctx context.Context, store *Store, agent AgentState) error {
	return recordInstall(ctx, store, agent, agent.ImageID, false, false, false, nil)
}

// Remove takes back exactly what this plugin's row says it added, and deletes the row.
// It never removes a row another wiring put in place: the flags say who added what.
//
// The two rows come back by different routes, because they went in by different routes.
// The MCP server is an image row, so a second install of the same image can still claim
// it, and the removal waits until no other install of that image needs it. The skill is
// an assignment on this agent alone, so no other agent's claim is consulted — taking it
// back cannot touch a co-resident agent that holds the same skill — and the flag alone
// decides: a wiring that found the skill already on the agent set no flag and so takes
// nothing back.
//
// An agent with a dreaming binding has its dreamer torn down first (DisableDreaming, mark
// then delete), and a teardown that fails stops the remove with the wiring in place. Every
// remaining dreaming binding's image counts as a claim on that image's MCP row: binds may
// be nil only where no dream store exists.
//
// Image tools are never disabled again: an enabled tool is harmless, and switching one off
// could undo a hand-wiring or a second agent's setup. The agent's own tool grant is
// different: it is this agent's alone, so a grant this wiring added is taken back.
//
// A grant that cannot be taken back because its agent or its skill row is gone (a 404) is
// not a failure of the remove: there is nothing left to undo, and a remove that failed
// there would leave the row stranded with no way to clear it. A refusal (a 403) is a
// failure, and the row stays to be tried again.
func Remove(ctx context.Context, hub Hub, store *Store, binds *dream.Store, credential, agentID string) ([]string, error) {
	row, err := store.Get(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if row.AgentID == "" {
		return nil, ErrNotInstalled
	}
	// Dreaming rides on this wiring; taking the wiring away first would leave a dreamer
	// working on a target with no memory tools.
	var dreamImages []string
	if binds != nil {
		if err := DisableDreaming(ctx, hub, binds, agentID); err != nil {
			return nil, fmt.Errorf("turning dreaming off first: %w", err)
		}
		all, err := binds.All(ctx)
		if err != nil {
			return nil, err
		}
		for _, b := range all {
			dreamImages = append(dreamImages, b.ImageID)
		}
	}

	var reverted []string

	// The tool grant comes back before the MCP row: an enabledTools entry naming a server
	// the agent no longer has is one the hub rejects on the agent's next edit. Only a grant
	// this wiring added is taken back, and only the one entry — the rest of the list is
	// sent back exactly as it was read.
	if row.AddedGrant {
		// A deleted agent answers 404 or, through the hub's API, 403; the gone rule settles
		// which, so a remove of a deleted agent's row is not stranded on the read.
		tools, err := hub.GetAgentTools(ctx, credential, row.AgentID)
		if err != nil {
			gone, goneErr := agentGoneAfter(ctx, hub, credential, row.AgentID, row.GroupID, err)
			if !gone {
				return nil, goneErr
			}
		}
		switch {
		case err != nil:
			reverted = append(reverted, fmt.Sprintf("the %s grant on agent %s was already gone", ToolGrant, row.AgentID))
		case Contains(tools, ToolGrant):
			if err := hub.SetAgentTools(ctx, credential, row.AgentID, Without(tools, ToolGrant)); err != nil {
				return nil, err
			}
			reverted = append(reverted, fmt.Sprintf("took %s from agent %s's enabled tools", ToolGrant, row.AgentID))
		}
	}

	// The image is read for the MCP row only. A gone image means there is nothing to
	// take back off it — but the skill lives on the agent now, and losing the image must
	// not mean losing the memory of a grant still sitting on a live agent.
	img, imgErr := hub.GetImage(ctx, credential, row.ImageID)
	imageGone := imgErr != nil && IsNotFound(imgErr)
	if imgErr != nil && !imageGone {
		return nil, imgErr
	}

	var newMCP *[]string
	if !imageGone {
		others, err := store.List(ctx)
		if err != nil {
			return nil, err
		}
		otherNeedsMCP := false
		for _, o := range others {
			if o.AgentID == row.AgentID || o.ImageID != row.ImageID {
				continue
			}
			otherNeedsMCP = otherNeedsMCP || o.AddedMCPServer
		}
		// A dreamer runs on its binding's image and needs the MCP row there as much as
		// any wired agent does, whichever wiring first put the row in place.
		otherNeedsMCP = otherNeedsMCP || Contains(dreamImages, row.ImageID)
		if row.AddedMCPServer && !otherNeedsMCP && Contains(img.MCPServers, MCPServerName) {
			merged := Without(img.MCPServers, MCPServerName)
			newMCP = &merged
			reverted = append(reverted, fmt.Sprintf("detached %s from image %s", MCPServerName, row.ImageID))
		}
		if newMCP != nil {
			if err := hub.UpdateImage(ctx, credential, row.ImageID, newMCP); err != nil {
				return nil, err
			}
		}
	}

	if row.AddedSkill {
		if err := hub.UnassignSkill(ctx, credential, SkillName, row.AgentID); err != nil {
			// A 404 says the grant is already nowhere to be taken from: the agent was
			// deleted out from under the row, or the skill row went with a plugin
			// reinstall. Either way the wiring this row remembers is over, and failing
			// here would strand the row with no way to clear it from the wizard — the
			// same dead end the gone-image branch above was written to avoid. Any other
			// error is a refusal or a failure to report, and the row is kept: it is what
			// says what still has to be taken back.
			if !IsNotFound(err) {
				return nil, err
			}
			reverted = append(reverted, fmt.Sprintf("the %s skill on agent %s was already gone", SkillName, row.AgentID))
		} else {
			reverted = append(reverted, fmt.Sprintf("took the %s skill from agent %s", SkillName, row.AgentID))
		}
	}

	// The row goes last: every write above has to have landed first, because the row is
	// what says what still has to be taken back. A removal that deleted the row first and
	// then failed its write would leave the rows in place with no memory of who to blame.
	return reverted, store.Delete(ctx, agentID)
}
