package setup

import (
	"strings"
	"testing"
)

// baseSnapshot is the state a fresh agent on a fresh instance is in: the agent
// exists, its image carries nothing of the plugin's, the plugin may act for the
// group, and the caller may write it. Every test starts here and changes the one
// fact it is about.
func baseSnapshot() (Input, Snapshot) {
	in := Input{AgentIDs: []string{"a-1"}}
	snap := Snapshot{
		Agents: map[string]AgentState{
			"a-1": {ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"},
		},
		Images: map[string]ImageState{
			"img-1": {ID: "img-1", DisplayName: "base image"},
		},
		ImageAgentCount: map[string]int{"img-1": 1},
		PluginGroups:    []string{"g-1"},
		CallerGroups:    []string{"g-1"},
		SkillAvailable:  true,
	}
	return in, snap
}

func kinds(ops []Op) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, op.Kind)
	}
	return out
}

func hasKind(ops []Op, kind string) bool {
	for _, op := range ops {
		if op.Kind == kind {
			return true
		}
	}
	return false
}

// TestPlanFreshAgentNamesAllThreeRows is the whole point of the preview: an agent whose
// image carries neither of the manifest's rows, whose tool grant does not name the
// plugin, and which holds no skill of the plugin's gets exactly three ops — the MCP
// server on the image, the tool grant and the skill on the agent — and nothing else. The three tools are not among them: a catalog that does not list them is
// not a problem to fix.
func TestPlanFreshAgentNamesAllThreeRows(t *testing.T) {
	in, snap := baseSnapshot()

	res := Plan(in, snap)

	if !res.Allowed() {
		t.Fatalf("verdict blocks a legal wiring: %v", res.Verdict.Blocking)
	}
	if len(res.Ops) != 3 || !hasKind(res.Ops, "mcpServer") || !hasKind(res.Ops, "grant") || !hasKind(res.Ops, "skill") {
		t.Errorf("ops = %v, want one mcpServer, one grant and one skill op", kinds(res.Ops))
	}
	for _, op := range res.Ops {
		if op.AgentID != "a-1" || op.AgentName != "Alpha" {
			t.Errorf("op %v does not name the agent it belongs to", op)
		}
		if op.Detail == "" {
			t.Errorf("op %v has no detail line to show", op)
		}
	}
}

// TestPlanAlreadyWiredIsNoOps pins the idempotence the re-apply loop and the repair
// button both rest on: an image that carries the server and an agent that already holds
// the skill produce nothing to write — and no warning, no block, nothing that reads like
// a problem. This is the loop that used to re-issue a write on every pass.
func TestPlanAlreadyWiredIsNoOps(t *testing.T) {
	in, snap := baseSnapshot()
	img := snap.Images["img-1"]
	img.MCPServers = []string{"other-mcp", MCPServerName}
	snap.Images["img-1"] = img
	a := snap.Agents["a-1"]
	a.Skills = []string{"some-skill", SkillName}
	a.EnabledTools = []string{"Read", ToolGrant}
	snap.Agents["a-1"] = a

	res := Plan(in, snap)

	if res.Planned() || !res.Allowed() {
		t.Fatalf("res = %+v, want no ops and no blocking", res)
	}
}

// TestPlanPartialWiringAddsOnlyWhatIsMissing is the read-modify-write rule seen from
// the preview: a hand-wired MCP server means the only op left is the skill — and the
// apply will send the server list as read, not a rebuilt one. The other direction holds
// too: a skill the agent already holds is never re-planned, whatever the image says.
func TestPlanPartialWiringAddsOnlyWhatIsMissing(t *testing.T) {
	in, snap := baseSnapshot()
	img := snap.Images["img-1"]
	img.MCPServers = []string{MCPServerName}
	snap.Images["img-1"] = img
	a := snap.Agents["a-1"]
	a.EnabledTools = []string{ToolGrant}
	snap.Agents["a-1"] = a

	res := Plan(in, snap)

	if len(res.Ops) != 1 || res.Ops[0].Kind != "skill" {
		t.Errorf("ops = %v, want only the skill op", kinds(res.Ops))
	}
}

// TestPlanTools covers the catalog rule in all three states: listed and off is an
// op, listed and on is nothing, and not listed at all is nothing — the MCP row
// carries the tools whether the catalog knows them or not, so their absence is not a
// defect to "fix" by inventing catalog entries.
func TestPlanTools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools []ImageTool
		want  int
	}{
		{"none listed", nil, 0},
		{"listed and off", []ImageTool{{Name: "add_memory", Enabled: false}}, 1},
		{"prefixed and off", []ImageTool{{Name: "mcp__plugin-memory__search_memories", Enabled: false}}, 1},
		{"listed and on", []ImageTool{{Name: "add_memory", Enabled: true}}, 0},
		{"someone else's tool", []ImageTool{{Name: "create_issue", Enabled: false}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, snap := baseSnapshot()
			img := snap.Images["img-1"]
			img.MCPServers = []string{MCPServerName}
			img.Tools = tc.tools
			a := snap.Agents["a-1"]
			a.Skills = []string{SkillName}
			a.EnabledTools = []string{ToolGrant}
			snap.Agents["a-1"] = a
			snap.Images["img-1"] = img

			res := Plan(in, snap)

			if got := len(res.Ops); got != tc.want {
				t.Errorf("ops = %v, want %d", kinds(res.Ops), tc.want)
			}
		})
	}
}

// TestPlanBlocks covers each refusal, and what makes a refusal worth its message:
// the reason names the agent, and the group refusal names the admin action that
// clears it — a block the operator cannot act on is just a dead end.
func TestPlanBlocks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Snapshot)
		wants  []string
	}{
		{
			"unknown agent",
			func(s *Snapshot) { delete(s.Agents, "a-1") },
			[]string{"no such agent"},
		},
		{
			"no image",
			func(s *Snapshot) {
				a := s.Agents["a-1"]
				a.ImageID = ""
				s.Agents["a-1"] = a
			},
			[]string{"no agent image"},
		},
		{
			"image unreadable",
			func(s *Snapshot) { delete(s.Images, "img-1") },
			[]string{"could not be read"},
		},
		{
			"group not granted to the plugin",
			func(s *Snapshot) { s.PluginGroups = []string{"other"} },
			[]string{"Group Access"},
		},
		{
			"group not writable by the caller",
			func(s *Snapshot) { s.CallerGroups = nil },
			[]string{"owner or writer"},
		},
		{
			"group unknown",
			func(s *Snapshot) {
				a := s.Agents["a-1"]
				a.GroupID = ""
				s.Agents["a-1"] = a
			},
			[]string{"no group"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, snap := baseSnapshot()
			tc.mutate(&snap)

			res := Plan(in, snap)

			if res.Allowed() {
				t.Fatalf("plan allows what it must block (%s)", tc.name)
			}
			if len(res.Ops) != 0 {
				t.Errorf("a blocked plan still carries ops: %v", kinds(res.Ops))
			}
			msg := res.Verdict.Blocking[0]
			for _, want := range tc.wants {
				if !strings.Contains(msg, want) {
					t.Errorf("block %q does not say %q", msg, want)
				}
			}
		})
	}
}

// TestPlanAdminWithNoGroupRoleIsAllowed is the hub's admin grant mirrored into the
// plan: a site administrator may write every group, so an admin whose role list names
// no group must not be blocked by the caller-write check — the hub would accept the
// very write the plan was refusing.
func TestPlanAdminWithNoGroupRoleIsAllowed(t *testing.T) {
	in, snap := baseSnapshot()
	snap.CallerGroups = nil
	snap.CallerIsAdmin = true

	res := Plan(in, snap)

	if !res.Allowed() {
		t.Fatalf("plan blocks an admin with no group role: %v", res.Verdict.Blocking)
	}
	if len(res.Ops) != 3 {
		t.Errorf("ops = %v, want the three wiring ops", kinds(res.Ops))
	}
}

// TestPlanAdminDoesNotPunchThroughThePluginGroupGrant is the other half: the admin
// grant covers the caller-write check only. A group the plugin itself may not act for
// still blocks — the re-apply loop runs on the plugin's identity, and no admin flag
// changes what that identity may keep alive.
func TestPlanAdminDoesNotPunchThroughThePluginGroupGrant(t *testing.T) {
	in, snap := baseSnapshot()
	snap.CallerGroups = nil
	snap.CallerIsAdmin = true
	snap.PluginGroups = []string{"other"}

	res := Plan(in, snap)

	if res.Allowed() {
		t.Fatal("an admin flag must not clear the plugin's own group grant")
	}
	if !strings.Contains(res.Verdict.Blocking[0], "Group Access") {
		t.Errorf("block %q does not name the fix", res.Verdict.Blocking[0])
	}
}

// TestPlanSharedImageWarns is the fact the operator must not learn from the apply:
// the image is shared, and wiring it wires the others too. A warning, not a block —
// shared images are legitimate, and saying so is the wizard's job.
func TestPlanSharedImageWarns(t *testing.T) {
	in, snap := baseSnapshot()
	snap.ImageAgentCount["img-1"] = 3

	res := Plan(in, snap)

	if !res.Allowed() {
		t.Fatalf("a shared image must not block: %v", res.Verdict.Blocking)
	}
	if len(res.Verdict.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one", res.Verdict.Warnings)
	}
	if !strings.Contains(res.Verdict.Warnings[0], "2 other agent") {
		t.Errorf("warning %q does not count the others", res.Verdict.Warnings[0])
	}
	// The warning names what is actually shared now: the image's rows. A skill grant
	// is not shared with anyone, and the warning must not claim it is.
	if !strings.Contains(res.Verdict.Warnings[0], "MCP") {
		t.Errorf("warning %q does not name what the sharing affects", res.Verdict.Warnings[0])
	}
}

// TestPlanSkillNotRegisteredWarnsInsteadOfPromising is the preview's contract: the
// hub has no memory-usage skill row yet, so the plan omits the skill op rather than
// previewing a write that would 404 — and says so, while still planning the MCP op the
// hub will accept.
func TestPlanSkillNotRegisteredWarnsInsteadOfPromising(t *testing.T) {
	in, snap := baseSnapshot()
	snap.SkillAvailable = false

	res := Plan(in, snap)

	if !res.Allowed() {
		t.Fatalf("an unregistered skill must not block the wiring: %v", res.Verdict.Blocking)
	}
	if hasKind(res.Ops, "skill") {
		t.Errorf("ops = %v, want no skill op for a skill the hub does not have", kinds(res.Ops))
	}
	if !hasKind(res.Ops, "mcpServer") {
		t.Errorf("ops = %v, want the MCP op still planned", kinds(res.Ops))
	}
	if len(res.Verdict.Warnings) != 1 || !strings.Contains(res.Verdict.Warnings[0], SkillName) {
		t.Errorf("warnings = %v, want one naming the %s skill", res.Verdict.Warnings, SkillName)
	}
}

// TestPlanRepeatedAgentCountedOnce is the pick-list hygiene rule: the same agent
// twice in the input is one set of ops, not two — and the apply that follows writes
// each row once.
func TestPlanRepeatedAgentCountedOnce(t *testing.T) {
	in, snap := baseSnapshot()
	in.AgentIDs = []string{"a-1", "a-1"}

	res := Plan(in, snap)

	if len(res.Ops) != 3 {
		t.Errorf("ops = %v, want the three ops once", kinds(res.Ops))
	}
}

// TestPlanOneBadAgentBlocksTheBatch pins the batch rule: one agent the plan must
// block makes the whole result unappliable — the ops for the good agents are shown,
// but Apply refuses the batch (TestApplyBlockedWritesNothing), so a wizard can never
// half-apply a pick the operator made as a whole.
func TestPlanOneBadAgentBlocksTheBatch(t *testing.T) {
	in, snap := baseSnapshot()
	in.AgentIDs = []string{"a-1", "a-2"}
	snap.Agents["a-2"] = AgentState{ID: "a-2", Name: "Beta"} // no image

	res := Plan(in, snap)

	if res.Allowed() {
		t.Fatalf("res = %+v, want blocked", res)
	}
}

// TestPlanGrant pins when the tool grant is planned. Since enabledTools is an explicit
// allowlist, an agent whose grant names neither the server nor each memory tool cannot
// call them, wired image or not; one that names them already needs nothing.
func TestPlanGrant(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools []string
		want  bool
	}{
		{"no grant at all", nil, true},
		{"other tools only", []string{"Read", "mcp__forgejo-mcp"}, true},
		{"server-level grant", []string{"Read", ToolGrant}, false},
		{"every tool by name", []string{"mcp__plugin-memory__add_memory", "mcp__plugin-memory__search_memories", "mcp__plugin-memory__list_memories"}, false},
		{"some tools by name", []string{"mcp__plugin-memory__add_memory"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, snap := baseSnapshot()
			a := snap.Agents["a-1"]
			a.EnabledTools = tc.tools
			snap.Agents["a-1"] = a

			res := Plan(in, snap)

			if got := hasKind(res.Ops, "grant"); got != tc.want {
				t.Errorf("ops = %v, grant planned = %t, want %t", kinds(res.Ops), got, tc.want)
			}
		})
	}
}
