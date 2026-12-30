package setup

import "fmt"

// Input is the wizard's request: the agents to wire, in the order the operator
// picked them. One agent or many — the plan and the apply take the same shape, so
// "wire this one" and "wire these five" are the same code path.
type Input struct {
	AgentIDs []string `json:"agentIds"`
}

// Snapshot is everything the plan reads, gathered by the caller and passed in whole.
// Plan is pure — it touches no hub and no store — which is what lets the preview and
// the apply answer from one function: the preview is Plan over a snapshot taken now,
// and the apply is Plan over a snapshot taken again immediately before it writes.
// Two functions that both compute "what is missing" would drift apart, and the
// preview would promise an apply the apply does not perform.
type Snapshot struct {
	// Agents holds the agents the plan was asked about, as the caller's credential
	// sees them. An agent missing from it is an agent the caller cannot read, which
	// the plan blocks rather than guesses at.
	Agents map[string]AgentState

	// Images holds the images those agents run on, keyed by image id.
	Images map[string]ImageState

	// ImageAgentCount counts the agents on each image across every agent the caller
	// can read. It is what lets the preview warn that wiring a shared image wires
	// every agent on it — a fact the operator should not learn from the apply.
	ImageAgentCount map[string]int

	// PluginGroups is the group list the plugin's background identity may act for.
	// Wiring an agent outside it would create an install the re-apply loop may not
	// touch — a wiring that silently decays — so the plan blocks it and names the
	// admin action that fixes it.
	PluginGroups []string

	// CallerGroups are the groups the requesting user may write (owner or writer).
	// The hub is the authority on any write; the plan refuses early so the preview
	// does not promise a write the hub will refuse.
	CallerGroups []string

	// CallerIsAdmin says the requesting user is a site administrator. The hub
	// grants admins write everywhere, so the CallerGroups check is skipped when
	// set — an admin whose role list names no group is exactly the case the hub
	// would accept and the plan used to refuse.
	CallerIsAdmin bool

	// Existing holds the install rows for the agents asked about, by agent id. It
	// lets a re-apply of a fully wired agent come back as no changes rather than a
	// rewrite, and it is where the added-flags of an existing row carry forward.
	Existing map[string]Install

	// SkillAvailable says the hub has the plugin's skill row — the answer of
	// Hub.SkillExists, read once per snapshot. A skill the hub does not have cannot be
	// assigned: the write would 404. So when this is false the plan omits the skill op
	// and warns, rather than previewing a write the hub will refuse.
	SkillAvailable bool
}

// Op is one change the apply would make. Every op names the agent it belongs to —
// the wizard shows the list as a whole, and an operator has to be able to see which
// agent each line is about.
type Op struct {
	AgentID   string `json:"agentId"`
	AgentName string `json:"agentName"`

	// Kind is what kind of row the op touches: "mcpServer" and "tool" are rows on the
	// agent's image, "skill" is a grant on the agent itself.
	Kind string `json:"kind"`

	// Name is the row being added or switched on.
	Name string `json:"name"`

	// Detail is the line the wizard shows: the change in a sentence, naming the image
	// an image write lands on or the agent a skill grant goes to.
	Detail string `json:"detail"`
}

// Verdict is the plan's judgement: Blocking refuses the apply, Warnings ride along
// with an apply that proceeds. Both are sentences, because the wizard shows them as
// written — a code the UI has to translate is a message nobody maintains.
type Verdict struct {
	Blocking []string `json:"blocking"`
	Warnings []string `json:"warnings"`
}

// Result is the plan: the ops an apply would perform, and the verdict over them. A
// result with no ops and no blocking is "already wired" — the healthy answer to a
// re-apply, not an error.
type Result struct {
	Ops     []Op    `json:"ops"`
	Verdict Verdict `json:"verdict"`
}

// Planned reports whether there is anything for an apply to do.
func (r Result) Planned() bool { return len(r.Ops) > 0 }

// Allowed reports whether an apply may proceed.
func (r Result) Allowed() bool { return len(r.Verdict.Blocking) == 0 }

// Plan answers "what would wiring these agents change, and may it be done at all".
// It reads only the snapshot — no hub call, no store write — which is the whole
// point: the preview route and the apply route both call this, so what the operator
// was shown is what the apply does, up to whatever moved between the two reads (and
// the apply re-reads before it writes, so even that is caught).
//
// An agent whose group the plugin may not act for, or whose group the caller may not
// write, blocks the whole result rather than being skipped: a wizard that quietly
// dropped half the picked agents would be answering a different question than the
// one was asked. A site admin may write every group — the hub grants it — so the
// caller-write check is skipped when Snapshot.CallerIsAdmin is set.
func Plan(in Input, snap Snapshot) Result {
	var res Result

	seen := make(map[string]bool, len(in.AgentIDs))
	for _, id := range in.AgentIDs {
		if seen[id] {
			continue
		}
		seen[id] = true

		agent, ok := snap.Agents[id]
		if !ok {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: no such agent on this instance, or you may not read it.", id))
			continue
		}
		if agent.ImageID == "" {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: this agent has no agent image, so there is nothing to wire.", agent.Name))
			continue
		}
		img, ok := snap.Images[agent.ImageID]
		if !ok {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: its image %s could not be read.", agent.Name, agent.ImageID))
			continue
		}
		if agent.GroupID == "" {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: the hub gave no group for this agent, so neither you nor the plugin's write access can be checked.", agent.Name))
			continue
		}
		if !Contains(snap.PluginGroups, agent.GroupID) {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: the plugin may not act for group %s, so nothing could keep this wiring alive after the first change. Grant the group under Plugins → Memory → Group Access, or set plugin.groupAccess in the chart.", agent.Name, agent.GroupID))
			continue
		}
		if !snap.CallerIsAdmin && !Contains(snap.CallerGroups, agent.GroupID) {
			res.Verdict.Blocking = append(res.Verdict.Blocking,
				fmt.Sprintf("%s: you are not an owner or writer of group %s, so the hub would refuse the write.", agent.Name, agent.GroupID))
			continue
		}

		res.Ops = append(res.Ops, planImage(agent, img)...)

		// The tool grant is the agent's allowlist: without ToolGrant in it the runtime
		// withholds every memory tool, however the image is wired.
		if !HoldsGrant(agent.EnabledTools) {
			res.Ops = append(res.Ops, Op{
				AgentID: agent.ID, AgentName: agent.Name,
				Kind: "grant", Name: ToolGrant,
				Detail: fmt.Sprintf("Add %s to agent %s's enabled tools, so it may call the memory tools.", ToolGrant, agent.Name),
			})
		}

		// The skill is the one grant that is not an image write: it goes to the agent
		// this line is about, and to no other agent on the image.
		if snap.SkillAvailable {
			if !Contains(agent.Skills, SkillName) {
				res.Ops = append(res.Ops, Op{
					AgentID: agent.ID, AgentName: agent.Name,
					Kind: "skill", Name: SkillName,
					Detail: fmt.Sprintf("Give the %s skill to agent %s, so it knows when to use its memory.", SkillName, agent.Name),
				})
			}
		} else {
			res.Verdict.Warnings = append(res.Verdict.Warnings,
				fmt.Sprintf("%s: the hub has not registered the %s skill yet, so it cannot be assigned; the plugin's skill is assigned once the plugin sync completes.", agent.Name, SkillName))
		}

		if others := snap.ImageAgentCount[agent.ImageID] - 1; others > 0 {
			res.Verdict.Warnings = append(res.Verdict.Warnings,
				fmt.Sprintf("%s: image %s is shared with %d other agent(s); wiring it changes the MCP server and tool catalog they all run on.",
					agent.Name, imageLabel(img), others))
		}
	}

	return res
}

// planImage is the missing-rows check for one agent's image: the rows the manifest
// registers that the image carries, added only where the image does not already carry
// them. A row already there — by hand, by an earlier apply, by anything — is left
// exactly as it is, and no op mentions it. The skill is not among them: it is granted to
// the agent, not to the image, and Plan adds that op itself.
func planImage(agent AgentState, img ImageState) []Op {
	var ops []Op
	label := imageLabel(img)

	if !Contains(img.MCPServers, MCPServerName) {
		ops = append(ops, Op{
			AgentID: agent.ID, AgentName: agent.Name,
			Kind: "mcpServer", Name: MCPServerName,
			Detail: fmt.Sprintf("Attach %s to image %s, so the agent reaches the memory tools.", MCPServerName, label),
		})
	}
	for _, name := range AgentTools {
		if tool, listed := findTool(img.Tools, name); listed && !tool.Enabled {
			ops = append(ops, Op{
				AgentID: agent.ID, AgentName: agent.Name,
				Kind: "tool", Name: name,
				Detail: fmt.Sprintf("Switch %s on in image %s's tool catalog.", name, label),
			})
		}
	}
	return ops
}

// imageLabel names an image the way a person would: its display name when it has
// one, its id otherwise — the id is what the write addresses, and a message that
// names neither is a message about an image nobody can find.
func imageLabel(img ImageState) string {
	if img.DisplayName != "" {
		return fmt.Sprintf("%s (%s)", img.DisplayName, img.ID)
	}
	return img.ID
}
