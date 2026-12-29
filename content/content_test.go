package content

import (
	"io/fs"
	"strings"
	"testing"
)

// maxSkillBody is the ceiling on a skill body the hub will store: it fetches the
// manifest's skills[].path and refuses a document of 64 KiB or more, so a longer
// file is not a skill row — it is a declaration that silently registers nothing.
const maxSkillBody = 64 << 10

func TestSkillNotEmpty(t *testing.T) {
	if strings.TrimSpace(Skill()) == "" {
		t.Error("Skill() is empty")
	}
}

// The skill is the only place an agent learns the plugin's tools exist, so it has
// to name all three of them.
func TestSkillNamesEveryAgentTool(t *testing.T) {
	skill := Skill()
	for _, want := range []string{"search_memories", "list_memories", "add_memory"} {
		if !strings.Contains(skill, want) {
			t.Errorf("skill does not mention %q", want)
		}
	}
}

// The skill names tools by their bare names, which is what an agent's tools/list
// carries. A hub-prefixed name (memory_add_memory) would name a tool the agent
// cannot see: the prefix belongs to the operator's view of the same tool, and
// this document is read by agents.
func TestSkillUsesBareToolNames(t *testing.T) {
	if strings.Contains(Skill(), "memory_") {
		t.Error("skill contains a hub-prefixed tool name")
	}
}

// What the skill replaces is a recipe of shell commands against a memory API:
// endpoints, an address in an environment variable, a bearer token, an owner
// named in every call. None of that is how these tools work — the plugin holds
// the address and the credential, and the caller is who the credential says —
// so none of it belongs in the text an agent reads.
func TestSkillCarriesNoHttpRecipe(t *testing.T) {
	skill := Skill()
	for _, forbidden := range []string{"curl", "user_id", "MEM0_API_URL", "MEM0_API_KEY", "http://", "https://"} {
		if strings.Contains(skill, forbidden) {
			t.Errorf("skill contains %q, which is the recipe it replaces", forbidden)
		}
	}
}

// The four things the skill exists to say, each pinned to the line that says it.
func TestSkillCoversWhenAndHow(t *testing.T) {
	skill := Skill()
	wants := []struct{ label, want string }{
		// When to search: at the start of a task, and before re-deciding.
		{"searching at the start of a task", "start of a task"},
		{"searching before a decision", "decided before"},
		// When to store: what outlives the run.
		{"storing what outlives the run", "outlive"},
		// Never secrets.
		{"never storing secrets", "Secret"},
		// How to phrase a query.
		{"phrasing a query as a question", "as a question"},
		// That scoping is automatic and per agent.
		{"memories are scoped automatically", "automatically"},
	}
	for _, w := range wants {
		if !strings.Contains(skill, w.want) {
			t.Errorf("skill says nothing about %s (looked for %q)", w.label, w.want)
		}
	}
}

// The hub stores the body verbatim, so the document has to be a whole SKILL.md:
// frontmatter naming the skill, whose name is the slug the manifest declares and
// the hub puts in the registry row (memory-usage).
func TestSkillCarriesFrontmatter(t *testing.T) {
	skill := Skill()
	if !strings.HasPrefix(skill, "---\n") {
		t.Fatalf("skill does not open with frontmatter: %q", firstLines(skill, 2))
	}
	front, _, ok := strings.Cut(strings.TrimPrefix(skill, "---\n"), "\n---")
	if !ok {
		t.Fatalf("skill frontmatter is not closed: %q", firstLines(skill, 8))
	}
	if !strings.Contains(front, "name: usage") {
		t.Errorf("frontmatter does not name the skill \"usage\":\n%s", front)
	}
	if !strings.Contains(front, "description:") {
		t.Errorf("frontmatter carries no description:\n%s", front)
	}
}

func TestSkillIsWithinTheHubSizeLimit(t *testing.T) {
	if n := len(Skill()); n >= maxSkillBody {
		t.Errorf("skill is %d bytes, the hub stores bodies below %d", n, maxSkillBody)
	}
}

// firstLines is the head of s, for a failure message that shows the shape of the
// document without printing all of it.
func firstLines(s string, n int) string {
	return strings.Join(strings.SplitN(s, "\n", n), "\n")
}

func TestDreamerPersonaIsNonEmpty(t *testing.T) {
	if strings.TrimSpace(DreamerPersona()) == "" {
		t.Error("DreamerPersona() is empty")
	}
}

func TestSkillsFSServesDreaming(t *testing.T) {
	body, err := fs.ReadFile(Skills(), "dreaming/SKILL.md")
	if err != nil {
		t.Fatalf("dreaming/SKILL.md is not served: %v", err)
	}
	skill := string(body)
	if !strings.Contains(skill, "name: dreaming") || !strings.Contains(skill, "description:") {
		t.Errorf("dreaming skill lacks frontmatter: %q", firstLines(skill, 4))
	}
	for _, want := range []string{"get_dream_context", "list_dream_memories", "update_memory", "merge_memories", "delete_memories", "reason", "historyYoung"} {
		if !strings.Contains(skill, want) {
			t.Errorf("dreaming skill does not mention %q", want)
		}
	}
	if strings.Contains(skill, "memory_") {
		t.Error("dreaming skill contains a hub-prefixed tool name")
	}
	if len(skill) >= maxSkillBody {
		t.Errorf("dreaming skill is %d bytes, over the hub limit", len(skill))
	}
}
