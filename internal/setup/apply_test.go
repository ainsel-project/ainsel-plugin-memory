package setup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// fakeWith is the state a wizard meets: one agent on one image, the plugin may act
// for the group, the image carries nothing, and the agent holds no skill of the
// plugin's. The agent's id and display name are deliberately unlike each other, so a
// write that addressed the name instead of the id cannot pass unnoticed.
func fakeWith(img ImageState) *FakeHub {
	return &FakeHub{
		Agents: []AgentState{{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"}},
		Images: map[string]ImageState{"img-1": img},
		Groups: []string{"g-1"},
	}
}

func callerGroups() []string { return []string{"g-1"} }

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestApplyWritesFullListAndGrantsTheSkillOnTheAgent is the whole write path: the image
// update carries the MCP list as read plus the addition (the image started with an
// unrelated server, and it survives the write verbatim), the skill is assigned to the
// agent by its resource id, and the install row records that this wiring added both.
func TestApplyWritesFullListAndGrantsTheSkillOnTheAgent(t *testing.T) {
	hub := fakeWith(ImageState{
		ID:         "img-1",
		MCPServers: []string{"someone-elses-mcp"},
	})
	store := openStore(t)
	ctx := context.Background()

	plan, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(plan.Ops) != 3 || len(outcomes) != 1 || outcomes[0].Error != "" {
		t.Fatalf("plan = %+v, outcomes = %+v", plan, outcomes)
	}

	if len(hub.UpdateBodies) != 1 {
		t.Fatalf("updates = %+v, want the MCP list in one write", hub.UpdateBodies)
	}
	body := hub.UpdateBodies[0]
	if !slices.Equal(body.MCPServers, []string{"someone-elses-mcp", MCPServerName}) {
		t.Errorf("mcpServers = %v, want the read list plus the addition", body.MCPServers)
	}

	// The grant names the agent's id, not its display name — the route segment is
	// spelled {agentName} and takes the resource name, so a swapped field is a 404.
	if !slices.Equal(hub.Assignments, []string{SkillName + " a-1"}) {
		t.Errorf("assignments = %v, want the skill granted to agent id a-1", hub.Assignments)
	}
	for _, w := range hub.Writes {
		if strings.Contains(w, "Alpha") {
			t.Errorf("write %q addresses the agent by display name", w)
		}
	}
	// Read back: the agent the hub now reports carries the skill.
	if !slices.Contains(hub.Agents[0].Skills, SkillName) {
		t.Errorf("agent skills = %v, want %s on the agent", hub.Agents[0].Skills, SkillName)
	}

	row, err := store.Get(ctx, "a-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !row.AddedMCPServer || !row.AddedSkill {
		t.Errorf("row flags = %+v, want both added", row)
	}
	if row.AgentName != "Alpha" || row.GroupID != "g-1" || row.ImageID != "img-1" {
		t.Errorf("row identity = %+v", row)
	}
	if row.WiredAt.IsZero() {
		t.Error("row has no WiredAt")
	}
}

// TestApplyIsIdempotent is the reason the wizard can be pressed twice: the second
// apply plans nothing, so it writes nothing — not even a restatement of what is
// already there. The skill is the case that used to fail here: read from an image that
// could never report it, the grant was re-issued on every pass forever.
func TestApplyIsIdempotent(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	store := openStore(t)
	ctx := context.Background()

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("first Apply: %v", err)
	}
	writesAfterFirst := len(hub.Writes)
	assignsAfterFirst := len(hub.Assignments)

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("second Apply: %v", err)
	}
	if len(hub.Writes) != writesAfterFirst {
		t.Errorf("second apply wrote %v, want nothing", hub.Writes[writesAfterFirst:])
	}
	if len(hub.Assignments) != assignsAfterFirst {
		t.Errorf("second apply assigned %v, want no re-grant of a skill the agent holds", hub.Assignments[assignsAfterFirst:])
	}
}

// TestApplyKeepsHandWiringClaimedOrNot is the added-flags rule: a server that was
// already on the image when this wiring ran, and a skill the agent already held, are not
// claimed by it — so a later remove leaves both alone. The flag records who added what,
// and only the adding apply may set it.
func TestApplyKeepsHandWiringClaimedOrNot(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.Agents[0].Skills = []string{SkillName} // the skill was granted by hand
	store := openStore(t)
	ctx := context.Background()

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	row, _ := store.Get(ctx, "a-1")
	if row.AddedMCPServer {
		t.Error("the row claims a server it did not add")
	}
	if row.AddedSkill {
		t.Error("the row claims a skill it found already on the agent")
	}
	if len(hub.Assignments) != 0 {
		t.Errorf("assignments = %v, want no write for a skill the agent already holds", hub.Assignments)
	}
}

// TestApplyEnablesListedToolsThroughTheWholeCatalog is the catalog rule on the write
// side: the refresh's answer comes back with the memory tools listed and off, and the
// write restates the whole catalog — the unrelated tool included — with only the
// memory tools switched on.
func TestApplyEnablesListedToolsThroughTheWholeCatalog(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.RefreshTools = []ImageTool{
		{Name: "create_issue", Enabled: true},
		{Name: "add_memory", Enabled: false},
		{Name: "mcp__plugin-memory__search_memories", Enabled: false},
	}
	store := openStore(t)
	ctx := context.Background()

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	img := hub.Images["img-1"]
	if len(img.Tools) != 3 {
		t.Fatalf("catalog = %+v, want all three tools restated", img.Tools)
	}
	for _, tool := range img.Tools {
		if !tool.Enabled {
			t.Errorf("tool %s left off after the write", tool.Name)
		}
	}
	if !slices.Contains(hub.Writes, "tools img-1") {
		t.Errorf("writes = %v, want a tools write", hub.Writes)
	}
}

// TestApplySurvivesAFailedRefresh keeps the refresh in its place: it fills a
// catalog, and a refresh that fails leaves the wiring — which has already landed —
// intact. The tools ride on the MCP row whether the catalog knows them or not.
func TestApplySurvivesAFailedRefresh(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.RefreshErr = context.DeadlineExceeded
	store := openStore(t)
	ctx := context.Background()

	if _, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	} else if outcomes[0].Error != "" {
		t.Fatalf("outcome = %+v, want the apply to succeed", outcomes[0])
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID == "" {
		t.Error("the install row is missing after a failed refresh")
	}
}

// TestApplyBlockedWritesNothing is the batch rule on the write side: one agent the
// plan must block, and nothing at all is written — not even for the agent that was
// fine.
func TestApplyBlockedWritesNothing(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.Agents = append(hub.Agents, AgentState{ID: "a-2", Name: "Beta", ImageID: "img-2", GroupID: "g-locked"})
	hub.Images["img-2"] = ImageState{ID: "img-2"}
	store := openStore(t)
	ctx := context.Background()

	_, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1", "a-2"}}, callerGroups(), false)
	if err == nil {
		t.Fatal("Apply of a blocked batch returned no error")
	}
	var blocked *BlockedError
	if !asBlocked(err, &blocked) {
		t.Fatalf("err = %v, want a BlockedError", err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}
}

func asBlocked(err error, target **BlockedError) bool {
	if b, ok := err.(*BlockedError); ok {
		*target = b
		return true
	}
	return false
}

// TestRemoveTakesBackOnlyWhatItAdded is the whole reason the flags exist: the row added
// the server but found the skill already on the agent, and the remove detaches the
// server while the hand-granted skill stays exactly where it was.
func TestRemoveTakesBackOnlyWhatItAdded(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{"theirs", MCPServerName}})
	hub.Agents[0].Skills = []string{SkillName}
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: true, AddedSkill: false, WiredAt: testNow(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reverted, err := Remove(ctx, hub, store, nil, "tok", "a-1")
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if len(reverted) != 1 || !strings.Contains(reverted[0], MCPServerName) {
		t.Errorf("reverted = %v, want only the server", reverted)
	}
	img := hub.Images["img-1"]
	if slices.Contains(img.MCPServers, MCPServerName) || !slices.Contains(img.MCPServers, "theirs") {
		t.Errorf("mcpServers = %v, want the plugin's gone and theirs kept", img.MCPServers)
	}
	if len(hub.Unassignments) != 0 {
		t.Errorf("unassignments = %v, want the skill a hand-wiring granted left alone", hub.Unassignments)
	}
	if !slices.Contains(hub.Agents[0].Skills, SkillName) {
		t.Errorf("agent skills = %v, want the unclaimed skill kept", hub.Agents[0].Skills)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Error("the row survived its remove")
	}
}

// TestRemoveLeavesWhatAnotherAgentStillClaims is the shared-image half of the MCP rule:
// a second install of the same image still claims the server, so removing the first row
// must not detach it out from under the other. The skill is the contrast case: it is not
// shared, so taking it back from a-1 is correct even though a-2 holds the same skill —
// and a-2 must not be named in any write.
func TestRemoveLeavesWhatAnotherAgentStillClaims(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.Agents = append(hub.Agents,
		AgentState{ID: "a-2", Name: "Beta", ImageID: "img-1", GroupID: "g-1", Skills: []string{SkillName}})
	store := openStore(t)
	ctx := context.Background()

	for _, id := range []string{"a-1", "a-2"} {
		if err := store.Save(ctx, Install{
			AgentID: id, GroupID: "g-1", ImageID: "img-1",
			AddedMCPServer: true, AddedSkill: true, WiredAt: testNow(),
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}

	reverted, err := Remove(ctx, hub, store, nil, "tok", "a-1")
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	img := hub.Images["img-1"]
	if !slices.Contains(img.MCPServers, MCPServerName) {
		t.Errorf("mcpServers = %v, want the server kept for the other claimant", img.MCPServers)
	}
	if !slices.Equal(hub.Unassignments, []string{SkillName + " a-1"}) {
		t.Errorf("unassignments = %v, want only the removed agent's grant taken back", hub.Unassignments)
	}
	for _, w := range hub.Writes {
		if strings.Contains(w, "a-2") {
			t.Errorf("write %q touches the co-resident agent", w)
		}
	}
	if !slices.Contains(hub.Agents[1].Skills, SkillName) {
		t.Errorf("a-2 skills = %v, want its own grant untouched", hub.Agents[1].Skills)
	}
	if len(reverted) != 1 || !strings.Contains(reverted[0], SkillName) {
		t.Errorf("reverted = %v, want the skill reported back", reverted)
	}
}

// TestRemoveGoneImageStillTakesTheSkillBack is what changed about a deleted image: the
// MCP row went with it, but the skill grant sits on the agent, and losing the image must
// not mean losing the memory of a grant still on a live agent. The remove succeeds rather
// than failing forever on a 404 — and it unassigns.
func TestRemoveGoneImageStillTakesTheSkillBack(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.Agents[0].Skills = []string{SkillName}
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-1", GroupID: "g-1", ImageID: "img-gone",
		AddedMCPServer: true, AddedSkill: true, WiredAt: testNow(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reverted, err := Remove(ctx, hub, store, nil, "tok", "a-1")
	if err != nil {
		t.Fatalf("Remove of a gone image: %v", err)
	}
	if !slices.Equal(hub.Unassignments, []string{SkillName + " a-1"}) {
		t.Errorf("unassignments = %v, want the grant taken back despite the gone image", hub.Unassignments)
	}
	if len(reverted) != 1 || !strings.Contains(reverted[0], SkillName) {
		t.Errorf("reverted = %v, want the skill reported back", reverted)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Error("the row of a deleted image survived")
	}
}

// TestRemoveUnknownAgentIsErrNotInstalled is the answer the route turns into a 404:
// this plugin never wired that agent, so it has nothing to take back.
func TestRemoveUnknownAgentIsErrNotInstalled(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	store := openStore(t)

	if _, err := Remove(context.Background(), hub, store, nil, "tok", "nobody"); err != ErrNotInstalled {
		t.Errorf("err = %v, want ErrNotInstalled", err)
	}
}

// TestApplyRecordsFlagsAcrossReapplies is the sticky-flag rule: the first apply
// added the server, a later one (after drift) adds the skill, and the row still
// claims the server — a re-apply that forgot who added what would let a remove undo
// a wiring it never made.
func TestApplyRecordsFlagsAcrossReapplies(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	store := openStore(t)
	ctx := context.Background()

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// Drift: the skill grant is taken away, the server row stays.
	hub.Agents[0].Skills = nil

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("re-Apply: %v", err)
	}

	row, _ := store.Get(ctx, "a-1")
	if !row.AddedMCPServer || !row.AddedSkill {
		t.Errorf("row = %+v, want both flags kept through the re-apply", row)
	}
}

// TestApplyWithoutTheSkillRowGrantsNothingAndKeepsTheFlagOff is the snapshot's answer
// carried into the write: the hub has no skill row, so no assignment is attempted, the
// MCP wiring still lands, and the row does not claim a grant it never made.
func TestApplyWithoutTheSkillRowGrantsNothingAndKeepsTheFlagOff(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.SkillMissing = true
	store := openStore(t)
	ctx := context.Background()

	plan, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(outcomes) != 1 || outcomes[0].Error != "" {
		t.Fatalf("outcomes = %+v, want the MCP wiring to land", outcomes)
	}
	for _, op := range plan.Ops {
		if op.Kind == "skill" {
			t.Errorf("ops = %+v, want no skill op", plan.Ops)
		}
	}
	if len(hub.Assignments) != 0 {
		t.Errorf("assignments = %v, want nothing assigned", hub.Assignments)
	}
	row, _ := store.Get(ctx, "a-1")
	if row.AddedSkill {
		t.Error("the row claims a skill the hub does not even have")
	}
	if !row.AddedMCPServer {
		t.Error("the row does not claim the MCP server it did add")
	}
}

// TestApplyAssignmentRefusalIsTheAgentsError is the 403 case: the plugin may write the
// image but not the agent, so the refusal surfaces as that one agent's error. The row is
// still written when the apply claimed the server, and it claims only what landed: the MCP
// server the apply really put on the image, and no skill. A row that claimed the grant would
// be the lie the ordering prevents; a row that claimed nothing at all would be an image row
// nobody remembers adding, which no later remove could take back.
func TestApplyAssignmentRefusalIsTheAgentsError(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.AssignErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	_, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply of one failing agent: %v", err)
	}
	if len(outcomes) != 1 || !strings.Contains(outcomes[0].Error, "403") {
		t.Fatalf("outcomes = %+v, want the agent's error to name the refusal", outcomes)
	}
	if len(outcomes[0].Applied) != 0 {
		t.Errorf("applied = %+v, want nothing reported as applied", outcomes[0].Applied)
	}
	row, _ := store.Get(ctx, "a-1")
	if row.AgentID == "" {
		t.Fatal("the server the apply did attach is left with no row claiming it")
	}
	if !row.AddedMCPServer {
		t.Error("the row does not claim the MCP server whose write landed")
	}
	if row.AddedSkill {
		t.Error("the row claims a grant the hub refused")
	}
}

// TestApplyRefusedGrantWithNothingClaimedWritesNoRow is the other half of that: when the
// apply added no image row of its own — the server was already there — a refused grant has
// left nothing behind for a remove to undo, and the installs table stays as it was rather
// than recording an agent nothing was wired.
func TestApplyRefusedGrantWithNothingClaimedWritesNoRow(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.Agents[0].EnabledTools = []string{ToolGrant}
	hub.AssignErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	_, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(outcomes) != 1 || !strings.Contains(outcomes[0].Error, "403") {
		t.Fatalf("outcomes = %+v, want the refused grant as the agent's error", outcomes)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Errorf("row = %+v, want no row for a wiring that claimed nothing", row)
	}
}

// TestRemoveGoneAgentStillClearsTheRow is the remove's other gone resource: the install row
// claims a grant, but the agent it was granted to has been deleted, so the DELETE answers 404
// and there is nothing left to take back. The remove succeeds and the row goes — a remove
// that failed here would strand a row the wizard has no other way to clear, which is exactly
// the dead end the gone-image branch was written to avoid.
func TestRemoveGoneAgentStillClearsTheRow(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.UnassignErr = GoneErr("a-9")
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-9", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: false, AddedSkill: true, WiredAt: testNow(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reverted, err := Remove(ctx, hub, store, nil, "tok", "a-9")
	if err != nil {
		t.Fatalf("Remove of a wiring whose agent is gone: %v", err)
	}
	if len(reverted) != 1 || !strings.Contains(reverted[0], "already gone") {
		t.Errorf("reverted = %v, want the grant reported as already gone", reverted)
	}
	if row, _ := store.Get(ctx, "a-9"); row.AgentID != "" {
		t.Error("the row of a deleted agent survived, and no later remove can clear it")
	}
}

// TestRemoveRefusedUnassignKeepsTheRow is the contrast: a 403 is a refusal, not an absence.
// The grant may still be on a live agent, so the row — the only record of who added it — has
// to survive for the next try.
func TestRemoveRefusedUnassignKeepsTheRow(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.Agents[0].Skills = []string{SkillName}
	hub.UnassignErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-1", GroupID: "g-1", ImageID: "img-1",
		AddedSkill: true, WiredAt: testNow(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if _, err := Remove(ctx, hub, store, nil, "tok", "a-1"); err == nil {
		t.Fatal("Remove of a refused unassign reported success")
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID == "" || !row.AddedSkill {
		t.Errorf("row = %+v, want the row kept to say the grant is still owed", row)
	}
}

func testNow() (t time.Time) { return time.Now().UTC() }

// TestApplyRefusedGrantNamesTheRefusalOnTheRow is the same 403 read from the page rather
// than the pod log: the row the apply leaves behind says the grant was refused, in the
// column the Setup table already shows. The request error the route answers with is gone
// once the page reloads; the row is what the operator still has when they come back, and
// Repair — the recovery path for a wiring whose grant never landed — sits beside it.
func TestApplyRefusedGrantNamesTheRefusalOnTheRow(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.AssignErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	row, _ := store.Get(ctx, "a-1")
	if row.AgentID == "" {
		t.Fatal("the refused wiring left no row to read")
	}
	if want := RefusalDrift(ForbiddenErr()); row.Drift != want {
		t.Errorf("drift = %q, want the refusal (%q)", row.Drift, want)
	}
	if row.AddedSkill {
		t.Error("the row claims a grant the hub refused")
	}
}

// TestApplyRefusedGrantUpdatesAnExistingRow is the re-apply case: the server was already
// claimed, so the apply adds no row of its own — but the row is there, and it is the
// operator's signal, so the refusal replaces whatever it said before.
func TestApplyRefusedGrantUpdatesAnExistingRow(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.AssignErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: true, WiredAt: time.Now().UTC(), Drift: "re-attached " + MCPServerName,
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if _, _, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	row, _ := store.Get(ctx, "a-1")
	if want := RefusalDrift(ForbiddenErr()); row.Drift != want {
		t.Errorf("drift = %q, want the refusal (%q), not the older correction", row.Drift, want)
	}
}

// TestApplyCompletedGrantClearsTheRowsRefusal is the same row after the admin approves the
// permission: the apply that lands says the wiring is settled, so the refusal an earlier
// one recorded stops being what the page shows.
func TestApplyCompletedGrantClearsTheRowsRefusal(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	store := openStore(t)
	ctx := context.Background()

	if err := store.Save(ctx, Install{
		AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: true, WiredAt: time.Now().UTC(), Drift: RefusalDrift(ForbiddenErr()),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	_, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(outcomes) != 1 || outcomes[0].Error != "" {
		t.Fatalf("outcomes = %+v, want the grant to succeed", outcomes)
	}

	row, _ := store.Get(ctx, "a-1")
	if row.Drift != "" {
		t.Errorf("drift = %q, want the refusal cleared by the pass that granted", row.Drift)
	}
	if !row.AddedSkill {
		t.Error("the row does not claim the grant that landed")
	}
}

func dreamBinds(t *testing.T) *dream.Store {
	t.Helper()
	s, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// Removing the wiring of an agent that dreams tears its dreamer down first, mark then
// delete, and only then takes the wiring back: a dreamer must not outlive the memory it
// works on, and with dreaming one setting there is no per-agent switch to turn first.
func TestRemoveTearsDownDreamingFirst(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.Agents = append(hub.Agents, AgentState{ID: "d-1", GroupID: "g-1", ImageID: "img-1"})
	hub.Triggers = map[string]bool{"cron-1": true}
	store, binds := openStore(t), dreamBinds(t)
	ctx := context.Background()
	_ = store.Save(ctx, Install{AgentID: "a-1", GroupID: "g-1", ImageID: "img-1", AddedMCPServer: true, WiredAt: testNow()})
	_ = binds.Bind(ctx, dream.Binding{Dreamer: "d-1", Target: "a-1", GroupID: "g-1", ImageID: "img-1", TriggerID: "cron-1"})

	if _, err := Remove(ctx, hub, store, binds, "tok", "a-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hub.DeletedTriggers, []string{"cron-1"}) || !slices.Equal(hub.DeletedAgents, []string{"d-1"}) {
		t.Fatalf("deleted triggers %v agents %v, want the dreamer torn down", hub.DeletedTriggers, hub.DeletedAgents)
	}
	if all, _ := binds.All(ctx); len(all) != 0 {
		t.Fatalf("bindings = %+v", all)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Fatal("the wiring is still recorded")
	}
	if slices.Contains(hub.Images["img-1"].MCPServers, MCPServerName) {
		t.Fatal("the MCP row stayed for a dreamer that is gone")
	}
}

// A teardown that fails leaves the wiring in place, to be removed again.
func TestRemoveKeepsTheWiringWhenTheTeardownFails(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.DeletedAgentsFail = true
	store, binds := openStore(t), dreamBinds(t)
	ctx := context.Background()
	_ = store.Save(ctx, Install{AgentID: "a-1", GroupID: "g-1", ImageID: "img-1", AddedMCPServer: true, WiredAt: testNow()})
	_ = binds.Bind(ctx, dream.Binding{Dreamer: "d-1", Target: "a-1", GroupID: "g-1", ImageID: "img-1"})

	if _, err := Remove(ctx, hub, store, binds, "tok", "a-1"); err == nil {
		t.Fatal("want the teardown's error")
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID == "" {
		t.Fatal("row removed")
	}
	if all, _ := binds.All(ctx); len(all) != 1 || all[0].Drift != dream.DisablingDrift {
		t.Fatalf("bindings = %+v, want the marked row", all)
	}
}

// I3: a dreamer runs on its binding's image, so that image's MCP row stays while the
// binding does, even when another agent's removal would otherwise detach it.
func TestRemoveKeepsTheMCPRowADreamerRunsOn(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	store, binds := openStore(t), dreamBinds(t)
	ctx := context.Background()
	_ = store.Save(ctx, Install{AgentID: "a-1", GroupID: "g-1", ImageID: "img-1", AddedMCPServer: true, WiredAt: testNow()})
	// Another agent dreams, on img-1.
	_ = binds.Bind(ctx, dream.Binding{Dreamer: "d-1", Target: "a-9", GroupID: "g-1", ImageID: "img-1"})

	if _, err := Remove(ctx, hub, store, binds, "tok", "a-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(hub.Images["img-1"].MCPServers, MCPServerName) {
		t.Fatalf("mcp = %v, want the dreamer's MCP row kept", hub.Images["img-1"].MCPServers)
	}
}

func TestRejectedIsADefinitiveNoToAWrite(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&hubpkg.StatusError{Code: 400}, true},
		{&hubpkg.StatusError{Code: 403}, true},
		{&hubpkg.StatusError{Code: 404}, true},
		{fmt.Errorf("wrapped: %w", &hubpkg.StatusError{Code: 403}), true},
		{&hubpkg.StatusError{Code: 401}, false},
		{&hubpkg.StatusError{Code: 500}, false},
		{&hubpkg.StatusError{Code: 503}, false},
		{errors.New("connection reset"), false},
		{BadRequestErr(), true},
		{ForbiddenErr(), true},
		{GoneErr("x"), true},
		{ServerErr(), false},
	} {
		if got := Rejected(c.err); got != c.want {
			t.Errorf("Rejected(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// TestApplyAddsTheToolGrantAfterTheImage is the fix for agents that were wired but could
// not call one memory tool: the runtime withholds every tool enabledTools does not name.
// The grant goes out as the list the agent had plus ToolGrant — the hub replaces the
// list, so nothing already granted may drop — after the image write (the hub rejects a
// grant for a server the agent does not have), and the row claims it.
func TestApplyAddsTheToolGrantAfterTheImage(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.Agents[0].EnabledTools = []string{"Read", "mcp__forgejo-mcp"}
	store := openStore(t)
	ctx := context.Background()

	if _, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false); err != nil || outcomes[0].Error != "" {
		t.Fatalf("Apply: %v, outcomes = %+v", err, outcomes)
	}
	want := []ToolWrite{{AgentID: "a-1", EnabledTools: []string{"Read", "mcp__forgejo-mcp", ToolGrant}}}
	if !slices.EqualFunc(hub.ToolWrites, want, func(a, b ToolWrite) bool {
		return a.AgentID == b.AgentID && slices.Equal(a.EnabledTools, b.EnabledTools)
	}) {
		t.Errorf("tool writes = %+v, want %+v", hub.ToolWrites, want)
	}
	if i, j := slices.Index(hub.Writes, "update img-1"), slices.Index(hub.Writes, "grant a-1"); i < 0 || j < i {
		t.Errorf("writes = %v, want the image update before the grant", hub.Writes)
	}
	row, _ := store.Get(ctx, "a-1")
	if !row.AddedGrant {
		t.Errorf("row = %+v, want it to claim the grant", row)
	}
}

// TestApplyRefusedToolGrantKeepsTheImageClaim: the image row landed, the grant was
// refused. The row claims the server and not the grant, and the skill is not attempted.
func TestApplyRefusedToolGrantKeepsTheImageClaim(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1"})
	hub.SetToolsErr = ForbiddenErr()
	store := openStore(t)
	ctx := context.Background()

	_, outcomes, err := Apply(ctx, hub, store, "tok", Input{AgentIDs: []string{"a-1"}}, callerGroups(), false)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(outcomes) != 1 || !strings.Contains(outcomes[0].Error, "403") {
		t.Fatalf("outcomes = %+v, want the refused grant as the agent's error", outcomes)
	}
	row, _ := store.Get(ctx, "a-1")
	if !row.AddedMCPServer || row.AddedGrant || row.AddedSkill {
		t.Errorf("row = %+v, want only the MCP server claimed", row)
	}
	if len(hub.Assignments) != 0 {
		t.Errorf("assignments = %v, want none after a refused grant", hub.Assignments)
	}
}

// TestRemoveTakesBackOnlyTheGrantItAdded: Remove drops ToolGrant and nothing else from
// the agent's list when the row claims it, and leaves a grant someone else set alone.
func TestRemoveTakesBackOnlyTheGrantItAdded(t *testing.T) {
	for _, claimed := range []bool{true, false} {
		t.Run(fmt.Sprintf("claimed=%t", claimed), func(t *testing.T) {
			hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
			hub.Agents[0].EnabledTools = []string{"Read", ToolGrant}
			store := openStore(t)
			ctx := context.Background()
			if err := store.Save(ctx, Install{AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1", AddedGrant: claimed, WiredAt: time.Now()}); err != nil {
				t.Fatal(err)
			}

			if _, err := Remove(ctx, hub, store, nil, "tok", "a-1"); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			want := []string{"Read", ToolGrant}
			if claimed {
				want = []string{"Read"}
			}
			if got := hub.Agents[0].EnabledTools; !slices.Equal(got, want) {
				t.Errorf("enabledTools = %v, want %v", got, want)
			}
		})
	}
}

// TestRemoveGrantOfAGoneAgentIsNotAFailure: an agent deleted out from under its row
// answers 404 to the grant read; the remove still clears the row.
func TestRemoveGrantOfAGoneAgentIsNotAFailure(t *testing.T) {
	hub := fakeWith(ImageState{ID: "img-1", MCPServers: []string{MCPServerName}})
	hub.Agents = nil
	store := openStore(t)
	ctx := context.Background()
	if err := store.Save(ctx, Install{AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1", AddedGrant: true, WiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := Remove(ctx, hub, store, nil, "tok", "a-1"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Errorf("row = %+v, want it deleted", row)
	}
}
