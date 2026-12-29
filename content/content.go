// Package content holds the texts this plugin ships for an install: the skill
// an agent reads once the platform has given it the plugin's memory tools. It is
// embedded so the binary is self-contained — the hub fetches the skill from the
// plugin's own endpoint and registers the row, so the plugin never calls a skill
// API: declaring it in the manifest and serving it here is all of it.
//
// The skill names the plugin's tools by their bare names (add_memory,
// search_memories, list_memories) because agents see exactly those; an operator
// gets the platform's prefixed name for the same tool, and a prefixed name in a
// document agents read would name a tool they cannot call.
package content

import (
	"embed"
	"io/fs"
)

// skillsTree holds the skill documents, rooted at the directory the /skills/
// mount is served from: the manifest's "/skills/usage/SKILL.md" is the file
// "usage/SKILL.md" in the tree returned by Skills.
//
//go:embed skills/usage/SKILL.md skills/dreaming/SKILL.md
var skillsTree embed.FS

// usageSkillFile is the skill's path inside skillsTree, which is the manifest
// path with the "/skills/" prefix removed.
const usageSkillFile = "usage/SKILL.md"

// Skills returns the skill documents as a filesystem rooted at the skills
// directory, ready to serve with http.FS: pass it as server.Config.Skills. The
// hub fetches each path the manifest declares and stores the body it finds there,
// so this tree, ainsel-plugin.json's skills[] and the mount in internal/server
// are one change.
func Skills() fs.FS {
	sub, err := fs.Sub(skillsTree, "skills")
	if err != nil {
		// Unreachable: the "skills" directory is embedded, so fs.Sub cannot
		// fail for it.
		panic("content: embedded skills directory missing: " + err.Error())
	}
	return sub
}

// Skill returns the usage skill's SKILL.md, frontmatter included. It is served
// verbatim at the manifest's skill path, and the hub registers it read-only as
// memory-usage (managedBy plugin, tagged plugin:memory) — which uninstall removes
// again. Tests read the body through this rather than re-reading the file, so
// what they check is what an agent gets.
func Skill() string {
	body, err := fs.ReadFile(Skills(), usageSkillFile)
	if err != nil {
		// Unreachable: the file is embedded, and Skills() would have panicked
		// first if its directory were not there.
		panic("content: embedded skill missing: " + err.Error())
	}
	return string(body)
}

//go:embed dreamer-persona.md
var dreamerPersona string

// DreamerPersona is the persona text of the per-agent dreamer: a careful,
// conservative archivist of its target's memory. The dreamer agent is created
// with it; the dreaming skill carries the procedure.
func DreamerPersona() string { return dreamerPersona }
