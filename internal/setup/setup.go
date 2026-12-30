// Package setup wires an agent to this plugin: the plugin-memory MCP server row and
// the three agent tools when the image's own catalog lists them — both written onto the
// agent's image — and the tool grant (ToolGrant in the agent's enabledTools) and the
// memory-usage skill, which go to the agent itself.
//
// The manifest makes those rows exist; nothing attaches them to an agent. Until this
// package existed that was a hand-edit in AInsel's UI, and a hand-edit is a setup that
// drifts — an image recreated from the registry loses the rows it carries and the agent
// silently loses its memory tools. Setup writes them, the install table remembers what
// was written, and the re-apply loop puts them back when something else takes them away.
//
// The split matters: the MCP server and the tool catalog are image facts, so writing
// them touches every agent on the image; a skill grant is an agent fact, so assigning
// the skill touches the one agent it is for and no other.
//
// Everything additive. Setup never removes a row another wiring put on the image,
// never touches env (which is where an image's secrets live), and never deletes an
// agent or an image — the same rule the rest of this plugin keeps, extended to the
// one place where it writes the platform's resources instead of its own log.
package setup

import (
	"fmt"
	"strings"
	"time"
)

// The two rows the manifest registers, by the names the hub knows them under. One is
// attached to an image, the other to an agent, and the difference is what the two
// names are for.
const (
	// MCPServerName is the MCP server row: the manifest's server, served by the hub
	// at the plugin's agent-MCP endpoint. An image names MCP servers by registry
	// name, so this is the string that goes in the image's mcpServers list.
	MCPServerName = "plugin-memory"

	// SkillName is the skill row. The manifest ships the skill as "usage"; the hub
	// registers a plugin's skill under "<plugin-id>-<name>", so the row — and the
	// skill id an agent's skills list carries — is "memory-usage". It is the id the
	// assignment route addresses, so no name-to-id lookup is needed to grant it.
	SkillName = "memory-usage"

	// ToolGrant is the agent's tool grant for this plugin's MCP server: the one
	// enabledTools entry that grants every tool the server has, present and future.
	// Since the hub made enabledTools an explicit allowlist (ainsel #368), the runtime
	// withholds every tool the agent's grant does not name, so an agent whose image
	// carries the MCP server but whose grant lacks this entry cannot call one memory
	// tool. The grant is an agent fact, like the skill.
	ToolGrant = "mcp__" + MCPServerName
)

// HoldsGrant reports whether an agent's enabledTools already lets it call the memory
// tools: the server-level ToolGrant, or each of AgentTools by its full name.
func HoldsGrant(enabledTools []string) bool {
	if Contains(enabledTools, ToolGrant) {
		return true
	}
	for _, name := range AgentTools {
		if !Contains(enabledTools, toolCatalogPrefix()+name) {
			return false
		}
	}
	return true
}

// AgentTools are the three tools the plugin exposes to agents. They arrive through
// the MCP server row and need no enabling of their own; an image that lists them in
// its tool catalog can have them switched on explicitly, which is what makes them
// visible to an image whose catalog gates tools. Their absence from a catalog is
// not a problem — the MCP row alone is enough — so setup enables them when it can
// and never fails when it cannot.
var AgentTools = []string{"add_memory", "search_memories", "list_memories"}

// DreamSkillName is the dreaming skill's hub id, granted to every dreamer agent.
const DreamSkillName = "memory-dreaming"

// DreamTools are the five tools only a bound dreamer may call. They arrive through the
// same MCP server row as AgentTools; the plugin answers them for bound dreamers only.
var DreamTools = []string{"get_dream_context", "list_dream_memories", "update_memory", "merge_memories", "delete_memories"}

// toolCatalogPrefix is how an image's tool catalog can name a tool that arrives from
// an MCP server: the server's registry name wrapped around the tool's own. Both
// spellings are accepted when looking a tool up, because which one a catalog uses is
// the hub's choice, not this plugin's.
func toolCatalogPrefix() string { return "mcp__" + MCPServerName + "__" }

// AgentState is the part of an agent setup reads: which image it runs on, which group
// it is filed under, and which skills it carries. The image and the group decide what
// wiring is possible; the skills are the read that says whether this plugin's skill is
// already granted. Only the skill assignment is ever written.
type AgentState struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	ImageID string `json:"imageId"`
	GroupID string `json:"groupId"`

	// Skills are the skill ids the agent holds — the same ids the assignment route
	// addresses, SkillName among them once this plugin has granted its skill.
	Skills []string `json:"skills"`

	// EnabledTools is the agent's tool grant as the hub holds it — the full list, since
	// the hub replaces the list with whatever an update sends.
	EnabledTools []string `json:"enabledTools,omitempty"`

	// ManagedBy is the plugin stamp ("plugin-forgejo", ...) of whoever created the
	// agent, empty for one a human made in the console.
	ManagedBy string `json:"managedBy,omitempty"`
}

// ImageTool is one entry of an image's tool catalog.
type ImageTool struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// ImageState is the part of an agent image setup reads and writes. Env is
// deliberately absent: it is where an image's secrets are, and setup never reads it
// out or writes it back. A full-list update sends only the fields it changes, and
// the hub leaves the rest — including every secret — alone.
//
// Skills are absent for a different reason: a skill grant is an agent's, not an
// image's, so there is nothing here for setup to read or write.
type ImageState struct {
	ID          string
	DisplayName string
	MCPServers  []string
	Tools       []ImageTool
	// ManagedBy is the plugin stamp of the image's creator, empty for a human's.
	ManagedBy string `json:"managedBy,omitempty"`
}

// Install is one agent's wiring, remembered. The row is keyed by agent id — the
// agent is what the wiring is for, and an agent has exactly one image — and it
// records what this plugin added, so that removing a wiring takes back exactly
// that and nothing a hand-wiring or another agent's wiring put in place.
//
// It carries no secret: the image's env, where secrets are, is never read.
type Install struct {
	AgentID   string `json:"agentId"`
	AgentName string `json:"agentName"`
	GroupID   string `json:"groupId"`
	ImageID   string `json:"imageId"`

	// AddedMCPServer and AddedSkill say whether this wiring is the one that put the
	// row where it lives: the MCP server on the image, the skill on the agent. They
	// are sticky: once set by any apply of this row, they stay set, because the row is
	// the only memory of who added what.
	AddedMCPServer bool `json:"addedMcpServer"`
	AddedSkill     bool `json:"addedSkill"`
	// AddedGrant says this wiring put ToolGrant into the agent's enabledTools. Sticky
	// like the other two, and what Remove reads to decide whether to take it back.
	AddedGrant bool `json:"addedGrant"`

	WiredAt time.Time `json:"wiredAt"`

	// LastReconcile and Drift are the re-apply loop's pen: when it last looked at
	// this agent, and what the last pass that ran had to say about it. Drift is one of:
	// a correction it made, a grant the hub refused (the text RefusalDrift writes), or
	// empty — "looked, nothing had moved". It is never an older answer than the last
	// pass that could answer: a row that shows a stale correction while the wiring is
	// failing is the invisibility this column exists to remove.
	//
	// A pass that could not run a check — the image gone, the agent missing from the
	// list, the hub unreachable — leaves both fields as they were, because it has
	// nothing honest to write. Only the legacy phrase is dropped even then.
	LastReconcile *time.Time `json:"lastReconcile,omitempty"`
	Drift         string     `json:"drift,omitempty"`
}

// The drift text a pass writes. Both are fixed strings for one reason: the installs
// table is what an operator reads, and a refusal that reads the same every time is a
// thing they can learn to act on.
const (
	// LegacySkillDrift is the correction phrase builds wrote before the grant moved
	// from the image's enabledSkills to the agent's skill assignment. The hub stopped
	// reading the image's list — it accepts such a write and ignores it — so a row
	// still carrying the phrase reports a correction no version of this plugin can
	// make any more. It is dropped from the row on the first pass that reads it.
	LegacySkillDrift = "re-enabled the " + SkillName + " skill"

	// refusalPrefix is what a recorded refusal starts with, so a pass that cannot
	// check the grant can tell that the drift it is carrying is one.
	refusalPrefix = "cannot grant the "
)

// RefusalDrift is the row's text for a grant the hub refused: short, fixed, and
// naming the status the hub answered with. The wrapped hub error is not used — it is
// long, and for the same refusal it varies.
func RefusalDrift(err error) string {
	code := RefusalStatus(err)
	if code == 0 {
		return ""
	}
	return fmt.Sprintf("%s%s skill: hub refused (%d)", refusalPrefix, SkillName, code)
}

// IsRefusalDrift says whether drift text is a recorded refusal rather than a
// correction.
func IsRefusalDrift(drift string) bool { return strings.HasPrefix(drift, refusalPrefix) }

// StripLegacySkillDrift drops the image-era phrase from a joined drift line and
// nothing else: a row reading "re-attached plugin-memory; re-enabled the
// memory-usage skill" keeps the half of it that is still true.
func StripLegacySkillDrift(drift string) string {
	if drift == "" || !strings.Contains(drift, LegacySkillDrift) {
		return drift
	}
	kept := make([]string, 0, 2)
	for _, part := range strings.Split(drift, "; ") {
		if part != LegacySkillDrift {
			kept = append(kept, part)
		}
	}
	return JoinDrift(kept)
}

// JoinDrift is the drift line: what a pass had to say, joined the way the loop has
// always written it.
func JoinDrift(parts []string) string {
	return strings.Join(parts, "; ")
}

// Contains is the whole of the list logic the plan needs: is this name in this list.
// The hub's lists are plain string lists and order carries no meaning, so membership
// is the only question worth asking of them.
func Contains(list []string, name string) bool {
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}

// Union adds name to a copy of list when it is not already there. The read-modify-
// write rule runs through here: a full-list PUT replaces the image's list with the
// body's, so the body is always the list as read plus what setup adds — never a
// list rebuilt from what setup thinks should be there.
func Union(list []string, name string) []string {
	if Contains(list, name) {
		return list
	}
	out := make([]string, 0, len(list)+1)
	out = append(out, list...)
	return append(out, name)
}

// Without removes name from a copy of list. Only ever used on a row this plugin
// added, and only after checking no other install of the same image still needs it —
// which is a question only the image's MCP list can still ask: a skill assignment
// belongs to one agent and is taken back by one call.
func Without(list []string, name string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != name {
			out = append(out, v)
		}
	}
	return out
}

// findTool looks a tool up in an image's catalog under either spelling it may use —
// bare, or wrapped in the MCP server's prefix. ok says the catalog lists it at all,
// which is the difference between "present and switched off" (enable it) and "not
// in the catalog" (the MCP row already carries it; there is nothing to switch).
func findTool(tools []ImageTool, name string) (ImageTool, bool) {
	prefixed := toolCatalogPrefix() + name
	for _, t := range tools {
		if t.Name == name || t.Name == prefixed {
			return t, true
		}
	}
	return ImageTool{}, false
}
