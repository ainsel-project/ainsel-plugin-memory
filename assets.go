// Package memory embeds the files the memory plugin serves
// verbatim: the manifest it describes itself with, the built UI bundle the
// AInsel console loads at runtime, and — through the content package — the skill
// documents agents read. The manifest and the bundle live at the repo root so
// the go:embed patterns here can reach them.
package memory

import (
	"embed"
	"io/fs"

	"github.com/ainsel-project/ainsel-plugin-memory/content"
)

// ManifestJSON is the shipped plugin manifest, the source of truth served
// at GET /ainsel-plugin.json.
//
//go:embed ainsel-plugin.json
var ManifestJSON []byte

// uiDist holds the built UI bundle (ui/dist after `make ui`). The all:
// prefix keeps dotfiles so the directory is never empty for the embedder.
//
//go:embed all:ui/dist
var uiDist embed.FS

// UI returns the embedded UI bundle as a filesystem rooted at ui/dist,
// ready to serve with http.FS.
func UI() fs.FS {
	sub, err := fs.Sub(uiDist, "ui/dist")
	if err != nil {
		// Unreachable: the "ui/dist" directory is embedded, so fs.Sub
		// cannot fail for it.
		panic("memory: embedded ui/dist missing: " + err.Error())
	}
	return sub
}

// Skills returns the skill documents the plugin ships, rooted at the skills
// directory, ready to hand to server.Config.Skills: the manifest's
// "/skills/usage/SKILL.md" is the file "usage/SKILL.md" in this tree. The body
// lives in the content package, which is where its wording is tested — the file,
// the manifest's skills[] entry and the mount in internal/server are one change,
// because the hub registers the row from whatever it fetches at that path.
func Skills() fs.FS {
	return content.Skills()
}
