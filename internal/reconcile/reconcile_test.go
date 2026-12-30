package reconcile

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// loopFixture is a loop over one wired agent: the hub says the plugin may act for its
// group, the image starts in whatever state the case is about, and the agent carries
// whatever skills the case is about — the skill half of a pass reads the agent, not the
// image. The agent's id and display name differ, so a grant addressed by the wrong one
// cannot slip through.
func loopFixture(t *testing.T, img setup.ImageState, agentSkills []string) (*setup.FakeHub, *setup.Store, Loop) {
	t.Helper()
	hub := &setup.FakeHub{
		Images: map[string]setup.ImageState{"img-1": img},
		Groups: []string{"g-1"},
	}
	hub.Agents = []setup.AgentState{{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1", Skills: agentSkills, EnabledTools: []string{"Read", setup.ToolGrant}}}
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	if err := store.Save(context.Background(), setup.Install{
		AgentID: "a-1", AgentName: "Alpha", GroupID: "g-1", ImageID: "img-1",
		AddedMCPServer: true, AddedSkill: true, WiredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return hub, store, Loop{Hub: hub, Store: store, Every: time.Hour}
}

// TestOncePutsBackWhatWasRemoved is the loop's reason to exist: an image recreated from
// the registry lost the MCP row and the agent lost its skill grant, and one pass puts both
// back — additively, with the unrelated rows the image picked up in the meantime left
// alone, and the grant addressed to the agent's id.
func TestOncePutsBackWhatWasRemoved(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{"someone-elses"},
	}, nil)

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	img := hub.Images["img-1"]
	if !slices.Contains(img.MCPServers, setup.MCPServerName) {
		t.Errorf("mcpServers = %v, want the plugin's row back", img.MCPServers)
	}
	if !slices.Contains(img.MCPServers, "someone-elses") {
		t.Errorf("mcpServers = %v, want the unrelated row kept", img.MCPServers)
	}
	if !slices.Equal(hub.Assignments, []string{setup.SkillName + " a-1"}) {
		t.Errorf("assignments = %v, want the skill re-granted to agent id a-1", hub.Assignments)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if row.LastReconcile == nil {
		t.Error("the row has no LastReconcile after a pass")
	}
	if row.Drift == "" {
		t.Error("the row records no drift after a pass that corrected drift")
	}
}

// TestOnceLeavesAWiredImageAlone is the quiet case, which is the common one: an image
// that carries the server and an agent that holds the skill get no write at all — the pass
// stamps the row and clears the drift line. This is the pass that used to re-issue a
// skill write forever, because the read it checked could never report the grant.
func TestOnceLeavesAWiredImageAlone(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName},
	}, []string{setup.SkillName})

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}
	row, _ := store.Get(context.Background(), "a-1")
	if row.Drift != "" {
		t.Errorf("drift = %q, want the clean state recorded clean", row.Drift)
	}
}

// TestNeverRemoves is the loop's rule, tested as a rule: rows the image carries that
// no install claims — hand-wired, or added by a newer apply this pass has not read —
// survive every pass. The loop adds; it never takes away.
func TestNeverRemoves(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName, "extra-server"},
	}, []string{setup.SkillName, "someone-elses-skill"})

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want nothing touched", hub.Writes)
	}
}

// TestOnceSkipsAGroupThePluginMayNotActFor is the revoked-access case: the wiring
// exists, the group grant does not any more, and the loop keeps its hands off — a
// loop that wrote anyway would be acting for a group the admin has just said it may
// not act for.
func TestOnceSkipsAGroupThePluginMayNotActFor(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{ID: "img-1"}, nil)
	hub.Groups = []string{"someone-else"}

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none for an ungranted group", hub.Writes)
	}
}

// TestOnceSwitchesToolsBackOn covers the catalog half of the correction: tools
// listed and switched off come back on, restated as the whole catalog so no tool
// that was there is dropped.
func TestOnceSwitchesToolsBackOn(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName},
		Tools: []setup.ImageTool{
			{Name: "create_issue", Enabled: true},
			{Name: "list_memories", Enabled: false},
		},
	}, []string{setup.SkillName})

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	img := hub.Images["img-1"]
	for _, tool := range img.Tools {
		if !tool.Enabled {
			t.Errorf("tool %s still off after the pass", tool.Name)
		}
	}
	if len(img.Tools) != 2 {
		t.Errorf("catalog = %+v, want the unrelated tool kept", img.Tools)
	}
}

// TestOnceSurvivesOneBrokenInstall is the pass rule: a gone image is logged and the
// row kept — and the other install still gets its pass. One broken wiring is not a
// reason to stop keeping the rest.
func TestOnceSurvivesOneBrokenInstall(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{ID: "img-1"}, nil)
	ctx := context.Background()
	// The second agent exists, so its row is not a gone agent's row to drop.
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "a-2", GroupID: "g-1", ImageID: "img-gone"})

	if err := store.Save(ctx, setup.Install{
		AgentID: "a-2", GroupID: "g-1", ImageID: "img-gone",
		AddedMCPServer: true, WiredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if err := loop.Once(ctx); err != nil {
		t.Fatalf("Once with a gone image: %v", err)
	}

	// The gone image's row survives, and the live one was reconciled.
	if row, _ := store.Get(ctx, "a-2"); row.AgentID == "" {
		t.Error("the row of a gone image was dropped by the pass")
	}
	if !slices.Contains(hub.Images["img-1"].MCPServers, setup.MCPServerName) {
		t.Error("the live install was not reconciled beside the broken one")
	}
}

// TestOnceSkipsTheSkillHalfWhenTheHubHasNoSkillRow is the loop's answer matching the
// plan's: with no memory-usage row on the hub, there is nothing to grant, and a pass that
// tried would 404 for every wired agent on every pass forever — the same silent-forever
// retry this shape exists to end. The image half of the pass is unaffected: the server row
// still goes back on.
func TestOnceSkipsTheSkillHalfWhenTheHubHasNoSkillRow(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{ID: "img-1"}, nil)
	hub.SkillMissing = true

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once with no skill row: %v", err)
	}
	if len(hub.Assignments) != 0 {
		t.Errorf("assignments = %v, want no grant attempted against a skill the hub does not have", hub.Assignments)
	}
	if !slices.Contains(hub.Images["img-1"].MCPServers, setup.MCPServerName) {
		t.Error("the image half of the pass was skipped with the skill half")
	}
}

// TestOnceSkipsTheSkillHalfWhenTheSkillReadFails is the same skip for the other answer:
// a hub that will not answer the question (an unapproved skills:read) is not a "no", and
// treating it as one would be granting blind. Nothing is written on the skill side, and
// the pass still keeps the image.
func TestOnceSkipsTheSkillHalfWhenTheSkillReadFails(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{ID: "img-1"}, nil)
	hub.SkillExistsErr = setup.ForbiddenErr()

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once with the skill read refused: %v", err)
	}
	if len(hub.Assignments) != 0 {
		t.Errorf("assignments = %v, want no grant attempted when the skill read failed", hub.Assignments)
	}
	if !slices.Contains(hub.Images["img-1"].MCPServers, setup.MCPServerName) {
		t.Error("the image half of the pass was skipped with the skill half")
	}
}

// seedDrift puts the row into the state a decaying wiring is in: a line from an earlier
// pass, and a LastReconcile old enough for a test to tell the next one from it.
func seedDrift(t *testing.T, store *setup.Store, drift string) *time.Time {
	t.Helper()
	ctx := context.Background()
	when := time.Now().UTC().Add(-time.Hour)
	row, err := store.Get(ctx, "a-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	row.Drift = drift
	row.LastReconcile = &when
	if err := store.Save(ctx, row); err != nil {
		t.Fatalf("Save: %v", err)
	}
	return &when
}

// wiredImage is an image that needs nothing from the loop, so a test's only business is
// the grant.
func wiredImage() setup.ImageState {
	return setup.ImageState{ID: "img-1", MCPServers: []string{setup.MCPServerName}}
}

// TestOnceRecordsARefusedGrantOnTheRow is the failure the Setup page never showed. The hub
// refuses the assignment — the 403 of a route that asks for a permission the plugin does
// not hold — and the row says so, in place of the correction it was carrying. Showing the
// older line is what made a wiring that failed every pass read as one that had been fixed.
func TestOnceRecordsARefusedGrantOnTheRow(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	before := seedDrift(t, store, "re-attached "+setup.MCPServerName)
	hub.AssignErr = setup.ForbiddenErr()

	// One install's refusal is logged, not returned: it must not stop the pass from
	// keeping the other nine. What the operator sees is the row.
	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if want := setup.RefusalDrift(setup.ForbiddenErr()); row.Drift != want {
		t.Errorf("drift = %q, want the refusal (%q), not the previous correction", row.Drift, want)
	}
	if row.LastReconcile == nil || !row.LastReconcile.After(*before) {
		t.Errorf("lastReconcile = %v, want the refused pass stamped (%v)", row.LastReconcile, before)
	}
}

// TestOnceClearsTheRefusalOnceTheHubAccepts is the same row through the two passes that
// follow the admin approving the permission: the pass that grants says what it put back,
// and the one after it says nothing, because nothing had moved.
func TestOnceClearsTheRefusalOnceTheHubAccepts(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	seedDrift(t, store, "re-attached "+setup.MCPServerName)
	hub.AssignErr = setup.ForbiddenErr()
	ctx := context.Background()

	_ = loop.Once(ctx)

	hub.AssignErr = nil
	if err := loop.Once(ctx); err != nil {
		t.Fatalf("Once after the hub began accepting: %v", err)
	}
	row, _ := store.Get(ctx, "a-1")
	if want := "re-granted the " + setup.SkillName + " skill"; row.Drift != want {
		t.Errorf("drift = %q, want %q", row.Drift, want)
	}
	if !slices.Contains(hub.Assignments, setup.SkillName+" a-1") {
		t.Errorf("assignments = %v, want the agent to hold the skill", hub.Assignments)
	}

	if err := loop.Once(ctx); err != nil {
		t.Fatalf("Once with the wiring settled: %v", err)
	}
	row, _ = store.Get(ctx, "a-1")
	if row.Drift != "" {
		t.Errorf("drift = %q, want the settled pass to record nothing", row.Drift)
	}
}

// TestOnceDropsTheImageEraDriftPhrase is the stale row the upgrade left behind: the phrase
// was written by the build that granted the skill through the image's enabledSkills, which
// the hub stopped reading. Nothing can produce that line again, so the first pass after the
// upgrade takes it out — here, as the refusal that replaces it.
func TestOnceDropsTheImageEraDriftPhrase(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	seedDrift(t, store, "re-attached "+setup.MCPServerName+"; "+setup.LegacySkillDrift)
	hub.AssignErr = setup.ForbiddenErr()

	_ = loop.Once(context.Background())

	row, _ := store.Get(context.Background(), "a-1")
	if want := setup.RefusalDrift(setup.ForbiddenErr()); row.Drift != want {
		t.Errorf("drift = %q, want the refusal alone (%q)", row.Drift, want)
	}
}

// TestOnceDropsTheLegacyPhraseEvenWhenTheImageIsGone covers the pass that checks nothing:
// it still has no business leaving a line that can never be true again. It stamps nothing,
// because it looked at nothing.
func TestOnceDropsTheLegacyPhraseEvenWhenTheImageIsGone(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	before := seedDrift(t, store, "re-attached "+setup.MCPServerName+"; "+setup.LegacySkillDrift)
	hub.Images = map[string]setup.ImageState{}

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once with a gone image: %v", err)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if want := "re-attached " + setup.MCPServerName; row.Drift != want {
		t.Errorf("drift = %q, want the legacy phrase gone and the true half kept (%q)", row.Drift, want)
	}
	if row.LastReconcile == nil || !row.LastReconcile.Equal(*before) {
		t.Errorf("lastReconcile = %v, want the pass that skipped every check to leave it", row.LastReconcile)
	}
}

// TestOnceLeavesTheRowAloneWhenTheHubIsBroken is the line a refusal is drawn against: a hub
// that answers 500 says nothing about the wiring, so the row keeps what the last pass that
// could answer left on it. The pass still logs.
func TestOnceLeavesTheRowAloneWhenTheHubIsBroken(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	before := seedDrift(t, store, "re-attached "+setup.MCPServerName)
	hub.AssignErr = setup.ServerErr()

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if want := "re-attached " + setup.MCPServerName; row.Drift != want {
		t.Errorf("drift = %q, want the row untouched (%q)", row.Drift, want)
	}
	if row.LastReconcile == nil || !row.LastReconcile.Equal(*before) {
		t.Errorf("lastReconcile = %v, want it untouched", row.LastReconcile)
	}
}

// TestOnceKeepsARefusalAcrossAPassThatSkippedTheCheck is the case that would put the
// invisibility back: the agent is out of the list this pass, so the grant cannot be
// re-checked, and clearing the row because nothing was corrected would make a failing
// wiring read clean for as long as the agent stays away.
func TestOnceKeepsARefusalAcrossAPassThatSkippedTheCheck(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), nil)
	refusal := setup.RefusalDrift(setup.ForbiddenErr())
	before := seedDrift(t, store, refusal)
	// Present on the hub but out of the list: not gone, so the row is not dropped.
	hub.HiddenFromList = map[string]bool{"a-1": true}

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once with the agent out of the list: %v", err)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if row.Drift != refusal {
		t.Errorf("drift = %q, want the refusal kept while the grant goes unchecked (%q)", row.Drift, refusal)
	}
	if row.LastReconcile == nil || !row.LastReconcile.Equal(*before) {
		t.Errorf("lastReconcile = %v, want the pass that skipped the check to leave it", row.LastReconcile)
	}
}

// TestOnceClearsDriftOnACleanPass is the promise the row makes: an empty Drift since a
// nonempty LastReconcile means the last pass found nothing to fix. A pass that verified
// everything it owed clears a correction an earlier one left, rather than leaving it to be
// read as still-standing.
func TestOnceClearsDriftOnACleanPass(t *testing.T) {
	hub, store, loop := loopFixture(t, wiredImage(), []string{setup.SkillName})
	before := seedDrift(t, store, "re-attached "+setup.MCPServerName)

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	row, _ := store.Get(context.Background(), "a-1")
	if row.Drift != "" {
		t.Errorf("drift = %q, want the clean pass to clear it", row.Drift)
	}
	if row.LastReconcile == nil || !row.LastReconcile.After(*before) {
		t.Errorf("lastReconcile = %v, want the clean pass stamped", row.LastReconcile)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want a clean pass to write nothing to the hub", hub.Writes)
	}
}

// TestOnceGrantsTheMemoryToolsToAWiredAgent is the fix for rows written before the tool
// grant existed: the image carries the server and the agent holds the skill, but its
// enabledTools never named the plugin, so the runtime withheld every memory tool. One pass
// adds ToolGrant to the list as read, claims it on the row, and says so.
func TestOnceGrantsTheMemoryToolsToAWiredAgent(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName},
	}, []string{setup.SkillName})
	hub.Agents[0].EnabledTools = []string{"Read", "mcp__forgejo-mcp"}

	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("Once: %v", err)
	}

	if len(hub.ToolWrites) != 1 || !slices.Equal(hub.ToolWrites[0].EnabledTools, []string{"Read", "mcp__forgejo-mcp", setup.ToolGrant}) {
		t.Fatalf("tool writes = %+v, want the read list plus %s", hub.ToolWrites, setup.ToolGrant)
	}
	row, _ := store.Get(context.Background(), "a-1")
	if !row.AddedGrant {
		t.Errorf("row = %+v, want the grant claimed", row)
	}
	if !strings.Contains(row.Drift, setup.ToolGrant) {
		t.Errorf("drift = %q, want it to name the grant", row.Drift)
	}

	// The next pass finds the grant in place and writes nothing.
	if err := loop.Once(context.Background()); err != nil {
		t.Fatalf("second Once: %v", err)
	}
	if len(hub.ToolWrites) != 1 {
		t.Errorf("tool writes = %+v, want none on the second pass", hub.ToolWrites)
	}
}

// TestOnceRecordsARefusedToolGrant: a hub that refuses the grant leaves the refusal on
// the row, where the operator sees it, and the row claims no grant.
func TestOnceRecordsARefusedToolGrant(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName},
	}, []string{setup.SkillName})
	hub.Agents[0].EnabledTools = nil
	hub.SetToolsErr = setup.ForbiddenErr()

	_ = loop.Once(context.Background())

	row, _ := store.Get(context.Background(), "a-1")
	if row.AddedGrant || !setup.IsRefusalDrift(row.Drift) {
		t.Errorf("row = %+v, want the refusal recorded and no grant claimed", row)
	}
}

// TestOnceSkipsTheGrantOfAnAgentMissingFromTheList: the pass cannot say what an agent it
// did not see carries, so it writes no grant for it.
func TestOnceSkipsTheGrantOfAnAgentMissingFromTheList(t *testing.T) {
	hub, _, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{setup.MCPServerName},
	}, []string{setup.SkillName})
	hub.Agents = nil

	_ = loop.Once(context.Background())

	if len(hub.ToolWrites) != 0 {
		t.Errorf("tool writes = %+v, want none for an unseen agent", hub.ToolWrites)
	}
}

// TestOnceKeepsTheMCPClaimWhenTheGrantWriteFails: the image write landed before
// the agent grant failed with a non-refusal error. The row must still say that
// this pass attached the MCP row, otherwise Remove cannot take it back later.
func TestOnceKeepsTheMCPClaimWhenTheGrantWriteFails(t *testing.T) {
	hub, store, loop := loopFixture(t, setup.ImageState{
		ID:         "img-1",
		MCPServers: []string{"someone-elses"},
	}, []string{setup.SkillName})
	hub.Agents[0].EnabledTools = nil
	hub.SetToolsErr = setup.ServerErr()
	ctx := context.Background()

	row, err := store.Get(ctx, "a-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	row.AddedMCPServer = false
	row.AddedGrant = false
	row.Drift = ""
	if err := store.Save(ctx, row); err != nil {
		t.Fatalf("Save: %v", err)
	}

	_ = loop.Once(ctx)

	row, err = store.Get(ctx, "a-1")
	if err != nil {
		t.Fatalf("Get after Once: %v", err)
	}
	if !row.AddedMCPServer {
		t.Errorf("row = %+v, want the MCP claim persisted after the partial pass", row)
	}
	if row.AddedGrant {
		t.Errorf("row = %+v, want no grant claim when its write failed", row)
	}
	if want := "re-attached " + setup.MCPServerName; !strings.Contains(row.Drift, want) {
		t.Errorf("drift = %q, want it to contain %q", row.Drift, want)
	}
}
