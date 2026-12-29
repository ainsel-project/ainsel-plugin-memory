package server

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	memory "github.com/ainsel-project/ainsel-plugin-memory"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/manifest"
)

// routes builds a manifest that declares the paths New mounts, with one field
// left for a test to break.
func routes(apiBase, mcpPath, uiEntry string) *manifest.Manifest {
	m := &manifest.Manifest{ID: "memory", DisplayName: "Memory", Version: "0.1.0", PluginAPI: "1.1"}
	if apiBase != "" {
		m.API = &manifest.APISpec{BasePath: apiBase}
	}
	if mcpPath != "" {
		m.MCP = &manifest.MCPSpec{Path: mcpPath}
	}
	if uiEntry != "" {
		m.UI = &manifest.UISpec{Entry: uiEntry}
	}
	return m
}

// routesWithSkills is routes with skill declarations added, so a skills case
// breaks one path and nothing else.
func routesWithSkills(skills ...manifest.SkillSpec) *manifest.Manifest {
	m := routes("/api", "/mcp", "/ui/index.js")
	m.Skills = skills
	return m
}

// declaredSkill is one skills[] entry with its description filled in: the check
// under test only ever reads the path.
func declaredSkill(name, path string) manifest.SkillSpec {
	return manifest.SkillSpec{Name: name, Description: "How to use it", Path: path}
}

// testSkills is the skill tree New would serve: the document the shipped
// manifest declares, plus one more, so a declared path can be checked against a
// document that is there and one that is not. TestServerRoutes walks the same
// tree through the real mux.
func testSkills() fs.FS {
	return fstest.MapFS{
		"usage/SKILL.md": &fstest.MapFile{Data: []byte("# usage\n")},
		"guide/SKILL.md": &fstest.MapFile{Data: []byte("# guide\n")},
	}
}

// TestShippedManifestSkill pins the two phase-6 lists in the shipped manifest
// against what the binary holds. A skills[] entry is a document the hub comes to
// read and stores as a platform skill (memory-usage, managedBy plugin), so it has
// to name the one skill this plugin ships, at the path the server serves it at —
// the startup check below is what refuses any other. An mcp.audience entry is a
// rule about a tool the endpoint advertises, and the task that registers a tool
// names its audience in the same commit.
func TestShippedManifestSkill(t *testing.T) {
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		t.Fatalf("parse embedded manifest: %v", err)
	}

	if len(m.Skills) != 2 {
		t.Fatalf("manifest declares %d skills, want usage and dreaming: %+v", len(m.Skills), m.Skills)
	}
	// Name and path are what the hub puts in the registry row and the path it
	// fetches; the description is what the skill list and an agent's tool card show.
	want := manifest.SkillSpec{
		Name:        "usage",
		Description: "How an agent uses its own memory with the plugin's tools: search before you ask or decide, store the decisions, conventions and facts that outlive the run, never a secret. Every memory belongs to the agent that wrote it, automatically.",
		Path:        "/skills/usage/SKILL.md",
	}
	if m.Skills[0] != want {
		t.Errorf("manifest skills[0] = %+v, want %+v", m.Skills[0], want)
	}
	if got := m.Skills[1]; got.Name != "dreaming" || got.Path != "/skills/dreaming/SKILL.md" || got.Description == "" {
		t.Errorf("manifest skills[1] = %+v, want the dreaming skill at /skills/dreaming/SKILL.md with a description", got)
	}
	if m.MCP == nil {
		t.Fatal("manifest declares no mcp spec, but the server mounts /mcp")
	}
	// Every tool the plugin offers names its audience: the three the agent endpoint
	// registers are agents', the three the console reaches are operators'. An unlisted
	// tool is "both", which the hub reads as permission to offer it to an operator too —
	// and an operator gets a prefixed memory_add_memory in front of them that the
	// plugin will refuse.
	wantAudience := map[string]string{
		"add_memory":            manifest.AudienceAgent,
		"search_memories":       manifest.AudienceAgent,
		"list_memories":         manifest.AudienceAgent,
		"search_agent_memories": manifest.AudienceOperator,
		"list_agent_memories":   manifest.AudienceOperator,
		"get_memory_activity":   manifest.AudienceOperator,
		// The admin tools replay /api/setup/* routes, which refuse anybody but an admin.
		"get_settings":         manifest.AudienceOperator,
		"update_settings":      manifest.AudienceOperator,
		"get_dreaming_status":  manifest.AudienceOperator,
		"get_dreaming_metrics": manifest.AudienceOperator,
		"run_dreaming":         manifest.AudienceOperator,
		"get_eligibility":      manifest.AudienceOperator,
		// The dream tools are listed to every agent and answered only to a bound dreamer.
		"get_dream_context":   manifest.AudienceAgent,
		"list_dream_memories": manifest.AudienceAgent,
		"update_memory":       manifest.AudienceAgent,
		"merge_memories":      manifest.AudienceAgent,
		"delete_memories":     manifest.AudienceAgent,
	}
	if len(m.MCP.Audience) != len(wantAudience) {
		t.Errorf("manifest declares %d mcp.audience entries, want one per offered tool: %v",
			len(m.MCP.Audience), m.MCP.Audience)
	}
	for tool, want := range wantAudience {
		if got := m.ToolAudience(tool); got != want {
			t.Errorf(`ToolAudience(%q) = %q, want %q`, tool, got, want)
		}
	}
	// Which is what an unlisted tool means: the memory tools are named above precisely
	// because leaving them out would have said the opposite of what they are.
	if got := m.ToolAudience("delete_memory"); got != manifest.AudienceBoth {
		t.Errorf(`ToolAudience("delete_memory") = %q, want %q`, got, manifest.AudienceBoth)
	}

	// And the path above is a document the embedded tree holds: with a declaration
	// pointing at nothing, the plugin would start Ready and hand the hub a 404.
	if err := CheckManifestRoutes(m, memory.Skills()); err != nil {
		t.Errorf("CheckManifestRoutes with the shipped manifest and the embedded tree: %v", err)
	}
}

// TestCheckManifestRoutes pins the startup cross-check: the manifest is what the
// hub proxies by, the mounts are what the binary serves, and a manifest that
// renames a path without the route moving produces a plugin that looks healthy
// and answers nothing. Every mismatch has to say which side to fix.
func TestCheckManifestRoutes(t *testing.T) {
	tests := []struct {
		name       string
		m          *manifest.Manifest
		wantErr    string // substring of the joined error; "" means no error wanted
		wantAbsent string // substring that must NOT appear in the error
		// noSkills runs the check on a server that serves no skill tree, which is
		// how a plugin without skills is built.
		noSkills bool
	}{
		{
			name: "all three match the mounts",
			m:    routes("/api", "/mcp", "/ui/index.js"),
		},
		{
			name:       "api.basePath renamed",
			m:          routes("/apis", "/mcp", "/ui/index.js"),
			wantErr:    `api.basePath is "/apis"`,
			wantAbsent: "mcp.path",
		},
		{
			name:    "api section missing",
			m:       routes("", "/mcp", "/ui/index.js"),
			wantErr: `api.basePath`,
		},
		{
			name:    "mcp.path renamed",
			m:       routes("/api", "/mcp/v2", "/ui/index.js"),
			wantErr: `mcp.path is "/mcp/v2"`,
		},
		{
			name:    "mcp section missing",
			m:       routes("/api", "", "/ui/index.js"),
			wantErr: `mcp.path`,
		},
		{
			name:    "ui.entry outside the served prefix",
			m:       routes("/api", "/mcp", "/plugins/memory/index.js"),
			wantErr: `ui.entry is "/plugins/memory/index.js"`,
		},
		{
			name:    "ui.entry is the bare prefix",
			m:       routes("/api", "/mcp", "/ui"),
			wantErr: `ui.entry is "/ui"`,
		},
		{
			name:    "ui section missing",
			m:       routes("/api", "/mcp", ""),
			wantErr: `ui.entry`,
		},
		{
			// The skill tree is served under /skills/; a declaration pointing
			// elsewhere is a document the hub will never fetch successfully.
			name:       "skills[].path outside the served prefix",
			m:          routesWithSkills(declaredSkill("usage", "/static/usage.md")),
			wantErr:    `skills[0].path is "/static/usage.md"`,
			wantAbsent: "ui.entry",
		},
		{
			// Under the prefix is not yet enough: the document has to exist.
			name:       "skills[].path is not a served document",
			m:          routesWithSkills(declaredSkill("usage", "/skills/gone/SKILL.md")),
			wantErr:    `skills[0].path is "/skills/gone/SKILL.md"`,
			wantAbsent: "api.basePath",
		},
		{
			// A directory is not a document: the handler answers 404 for it, so
			// a manifest naming one points the hub at nothing.
			name:    "skills[].path is a directory",
			m:       routesWithSkills(declaredSkill("usage", "/skills/usage")),
			wantErr: `skills[0].path is "/skills/usage"`,
		},
		{
			name:    "skills[].path is a served document",
			m:       routesWithSkills(declaredSkill("usage", "/skills/usage/SKILL.md")),
			wantErr: "",
		},
		{
			// A plugin that declares skills while serving no tree at all points
			// every declaration at a 404.
			name:     "skills declared with no tree served",
			m:        routesWithSkills(declaredSkill("usage", "/skills/usage/SKILL.md")),
			wantErr:  "serves no skill documents",
			noSkills: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The tree holding the declared document, except where the case is
			// about a server that serves no skill tree at all.
			skills := testSkills()
			if tt.noSkills {
				skills = nil
			}
			err := CheckManifestRoutes(tt.m, skills)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckManifestRoutes = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("CheckManifestRoutes = nil, want an error mentioning %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to mention %q", err, tt.wantErr)
			}
			// A mismatch must not drag the other checks' wording along, or the
			// message stops telling the author which line to edit.
			if tt.wantAbsent != "" && strings.Contains(err.Error(), tt.wantAbsent) {
				t.Errorf("error = %v, should not mention %q", err, tt.wantAbsent)
			}
		})
	}

	t.Run("two mismatches are both reported", func(t *testing.T) {
		// Both problems at once, so a copier who renamed two paths fixes both on
		// the first run instead of one per restart.
		err := CheckManifestRoutes(routes("/apis", "/mcp/v2", "/ui/index.js"), testSkills())
		if err == nil {
			t.Fatal("CheckManifestRoutes = nil, want both mismatches")
		}
		for _, want := range []string{`api.basePath is "/apis"`, `mcp.path is "/mcp/v2"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to mention %q", err, want)
			}
		}
	})

	t.Run("two broken skills are both reported", func(t *testing.T) {
		// The same rule on the same list: both declarations are named, in order,
		// so one run says everything that is wrong.
		err := CheckManifestRoutes(routesWithSkills(
			declaredSkill("gone", "/skills/gone/SKILL.md"),
			declaredSkill("elsewhere", "/static/elsewhere.md"),
		), testSkills())
		if err == nil {
			t.Fatal("CheckManifestRoutes = nil, want both skill mismatches")
		}
		got := err.Error()
		for _, want := range []string{`skills[0].path is "/skills/gone/SKILL.md"`, `skills[1].path is "/static/elsewhere.md"`} {
			if !strings.Contains(got, want) {
				t.Errorf("error = %v, want it to mention %q", got, want)
			}
		}
		if strings.Index(got, "skills[0]") > strings.Index(got, "skills[1]") {
			t.Errorf("skill errors are not in declaration order: %q", got)
		}
	})
}

// TestCheckManifestRoutesShippedManifest runs the check against the manifest the
// template actually ships and embeds: it is the worked example every copier
// starts from, so it has to pass the check its own server applies.
func TestCheckManifestRoutesShippedManifest(t *testing.T) {
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		t.Fatalf("parse embedded manifest: %v", err)
	}
	if err := CheckManifestRoutes(m, memory.Skills()); err != nil {
		t.Errorf("the shipped manifest fails its own route check: %v", err)
	}
}

// TestShippedManifestIsValid checks the manifest the plugin ships with
// against the platform rules: it must parse, identify itself as the
// memory plugin, target a plugin API the host accepts, name the component
// its page renders, and fill a known slot.
func TestShippedManifestIsValid(t *testing.T) {
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		t.Fatalf("Parse(shipped manifest) = error, want none: %v", err)
	}
	if m.ID != "memory" {
		t.Errorf("manifest ID = %q, want %q", m.ID, "memory")
	}
	ok, err := manifest.Compatible(m.PluginAPI, manifest.HostAPIVersion)
	if err != nil {
		t.Fatalf("Compatible(%q, %q) = error, want none: %v", m.PluginAPI, manifest.HostAPIVersion, err)
	}
	if !ok {
		t.Errorf("Compatible(%q, %q) = false, want true", m.PluginAPI, manifest.HostAPIVersion)
	}
	if m.UI == nil {
		t.Fatal("manifest has no ui spec, want pages and slots to be set")
	}
	// The console imports the bundle once and resolves each page by the name in
	// ui.pages[].component, so the page has to name an export the bundle has.
	var page *manifest.Page
	for i := range m.UI.Pages {
		if m.UI.Pages[i].Path == "/" {
			page = &m.UI.Pages[i]
		}
	}
	if page == nil {
		t.Fatalf("manifest has no page at path %q: %+v", "/", m.UI.Pages)
	}
	if page.Component != "MemoriesPage" {
		t.Errorf(`page "/" component = %q, want "MemoriesPage"`, page.Component)
	}
	// Every slot the manifest fills has to name an export the bundle carries —
	// the console resolves the name and renders nothing without it.
	for slot, want := range map[string]string{
		"invocation.panel": "MemoryInvocationPanel",
		"persona.panel":    "MemoryPersonaPanel",
		"agent.panel":      "MemoryAgentPanel",
	} {
		if got := m.UI.Slots[slot]; got != want {
			t.Errorf(`ui.slots[%q] = %q, want %q`, slot, got, want)
		}
	}

	// Where the page sits in the console. `section` is one of the console's own
	// sections — the memory list belongs with the platform's own observability
	// screens, not in a plugin section of its own — and `icon` is the name of a
	// registered console icon, so a name the console does not have renders nothing.
	if page.Label != "Memories" || page.Section != "Observability" || page.Icon != "brain" {
		t.Errorf(`page "/" = label %q, section %q, icon %q; want "Memories" in "Observability" with icon "brain"`,
			page.Label, page.Section, page.Icon)
	}

	// The wording the hub and the console show, pinned to the plan's so a reword is a
	// deliberate change to the manifest rather than a drift in one file.
	if m.Description != "Agent memory via mem0, and a look into it from AInsel." {
		t.Errorf("description = %q, want the wording the plan pins", m.Description)
	}

	// The permissions the hub calls of the later tasks need, declared up front so an
	// installer approves them once. Each is in the closed v1 vocabulary, which Parse
	// enforces; declaring them here is what makes the admin's grant (and the chart's
	// plugin.approvedPermissions) a decision about something real. The setup wizard
	// added the writes: the agent list it picks from is read as the caller, wiring an
	// agent is a read and a write of the image it runs on, and granting the
	// memory-usage skill is a write of the agent itself — the hub authorises a skill
	// assignment against the agent, so `agents:write` is unavoidable and `skills:read`
	// pays for proving the skill row exists before the plan promises the grant.
	// Everything else there is still a read.
	wantPermissions := []string{"agents:read", "agents:write", "agent-images:read", "agent-images:write", "personas:read", "skills:read", "invocations:read", "observability:read", "triggers:read", "triggers:write"}
	if got := strings.Join(m.Permissions, ","); got != strings.Join(wantPermissions, ",") {
		t.Errorf("permissions = %v, want %v", m.Permissions, wantPermissions)
	}
}

// TestShippedManifestRejectsUnknownField checks that the shipped manifest is
// still parsed strictly: a key the schema does not know about must be rejected,
// not silently dropped.
func TestShippedManifestRejectsUnknownField(t *testing.T) {
	// Take the shipped manifest and append an "extra" member before the
	// closing brace.
	body := strings.TrimSpace(string(memory.ManifestJSON))
	if !strings.HasSuffix(body, "}") {
		t.Fatalf("shipped manifest does not end with '}': %q", body)
	}
	data := strings.TrimSuffix(body, "}") + `,"extra":1}`

	_, err := manifest.Parse([]byte(data))
	if err == nil {
		t.Fatal("Parse(manifest with unknown field) = nil error, want rejection")
	}
	if !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("Parse error = %v, want it to contain %q", err, "unknown field")
	}
}
