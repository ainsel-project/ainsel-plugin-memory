package server

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	memory "github.com/ainsel-project/ainsel-plugin-memory"
	"github.com/ainsel-project/ainsel-plugin-memory/content"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/api"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/manifest"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// testUI is a UI bundle with two assets — one at the root and one in a
// subdirectory — so the /ui/ routes can be checked without a build step.
func testUI() fs.FS {
	return fstest.MapFS{
		"index.js":         &fstest.MapFile{Data: []byte("export const MemoriesPage = 1")},
		"assets/index.css": &fstest.MapFile{Data: []byte(":root{}")},
	}
}

// TestServerRoutes walks every route the plugin serves, including the ones a
// stranger will probe: a directory must not be listed, and a request aimed at
// the manifest through /ui/ must not end up serving it.
func TestServerRoutes(t *testing.T) {
	h := New(Config{
		ManifestJSON: memory.ManifestJSON,
		UI:           testUI(),
		Skills:       testSkills(),
		Version:      "0.1.0",
	})

	tests := []struct {
		name string
		// Fields with a want* of "" leave that part unchecked.
		method       string
		target       string
		header       http.Header // what the hub would have left on the request
		wantStatus   int
		wantBody     string // exact body, for the bytes served as-is
		wantContains string // substring of the body, for everything else
		wantType     string // Content-Type prefix
	}{
		{
			name:       "manifest is served verbatim",
			method:     http.MethodGet,
			target:     "/ainsel-plugin.json",
			wantStatus: http.StatusOK,
			wantBody:   string(memory.ManifestJSON),
			wantType:   "application/json",
		},
		{
			name:       "manifest is not served for other methods",
			method:     http.MethodPost,
			target:     "/ainsel-plugin.json",
			wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name:       "health check",
			method:     http.MethodGet,
			target:     "/healthz",
			wantStatus: http.StatusOK,
			wantBody:   "ok",
		},
		{
			// A plugin built without the API mounted: the manifest declares api.basePath
			// "/api", and nothing serves under it. With the API mounted, its own routes
			// answer — TestServerMountsEveryAPIRoute.
			name:       "no api without a handler",
			method:     http.MethodGet,
			target:     "/api/anything",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "ui asset",
			method:     http.MethodGet,
			target:     "/ui/index.js",
			wantStatus: http.StatusOK,
			wantBody:   "export const MemoriesPage = 1",
			wantType:   "text/javascript",
		},
		{
			name:       "nested ui asset",
			method:     http.MethodGet,
			target:     "/ui/assets/index.css",
			wantStatus: http.StatusOK,
			wantBody:   ":root{}",
			wantType:   "text/css",
		},
		{
			name:       "missing ui asset",
			method:     http.MethodGet,
			target:     "/ui/missing.js",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "ui root is not listed",
			method:     http.MethodGet,
			target:     "/ui/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "ui subdirectory is not listed",
			method:     http.MethodGet,
			target:     "/ui/assets/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "ui cannot serve the manifest by traversal",
			method:     http.MethodGet,
			target:     "/ui/../ainsel-plugin.json",
			wantStatus: http.StatusNotFound,
		},
		{
			// The hub fetches skills[].path and stores the body as markdown, so
			// the document is served as markdown rather than as sniffed text.
			name:       "skill document",
			method:     http.MethodGet,
			target:     "/skills/guide/SKILL.md",
			wantStatus: http.StatusOK,
			wantBody:   "# guide\n",
			wantType:   "text/markdown; charset=utf-8",
		},
		{
			name:       "missing skill document",
			method:     http.MethodGet,
			target:     "/skills/guide/MISSING.md",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "skills root is not listed",
			method:     http.MethodGet,
			target:     "/skills/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "skill directory is not listed",
			method:     http.MethodGet,
			target:     "/skills/guide/",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "skills cannot serve the manifest by traversal",
			method:     http.MethodGet,
			target:     "/skills/../ainsel-plugin.json",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "unknown path",
			method:     http.MethodGet,
			target:     "/nope",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "mcp without a handler",
			method:     http.MethodPost,
			target:     "/mcp",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.target, nil)
			for name, values := range tt.header {
				for _, v := range values {
					req.Header.Add(name, v)
				}
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			res := rec.Result()
			if res.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %q, location %q)",
					res.StatusCode, tt.wantStatus, rec.Body.String(), res.Header.Get("Location"))
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Errorf("body = %q, want %q", rec.Body.String(), tt.wantBody)
			}
			if tt.wantContains != "" && !strings.Contains(rec.Body.String(), tt.wantContains) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), tt.wantContains)
			}
			if tt.wantType != "" && !strings.HasPrefix(res.Header.Get("Content-Type"), tt.wantType) {
				t.Errorf("Content-Type = %q, want prefix %q", res.Header.Get("Content-Type"), tt.wantType)
			}
		})
	}
}

// TestServerServesTheShippedSkillAtItsManifestPath walks the path the shipped
// manifest declares through the real mux with the real embedded tree. The hub
// fetches that path from the plugin's own endpoint — not through the proxy's /ui
// or /api surface, which answer 401 without a credential — and registers the body
// it gets as the memory-usage skill, so declaration, mount and body have to answer
// as one: a 404 here is a skill row holding nothing.
func TestServerServesTheShippedSkillAtItsManifestPath(t *testing.T) {
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		t.Fatalf("parse embedded manifest: %v", err)
	}
	if len(m.Skills) != 2 {
		t.Fatalf("manifest declares %d skills, want usage and dreaming", len(m.Skills))
	}
	// The dreaming skill is served too, as the markdown the embedded tree holds.
	dh := New(Config{ManifestJSON: memory.ManifestJSON, Skills: memory.Skills(), Version: "0.1.0"})
	drec := httptest.NewRecorder()
	dh.ServeHTTP(drec, httptest.NewRequest(http.MethodGet, m.Skills[1].Path, nil))
	if drec.Result().StatusCode != http.StatusOK || !strings.Contains(drec.Body.String(), "name: dreaming") {
		t.Errorf("GET %s = %d, want the dreaming skill", m.Skills[1].Path, drec.Result().StatusCode)
	}

	h := New(Config{ManifestJSON: memory.ManifestJSON, Skills: memory.Skills(), Version: "0.1.0"})

	req := httptest.NewRequest(http.MethodGet, m.Skills[0].Path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want %d (body %q)", m.Skills[0].Path, res.StatusCode, http.StatusOK, rec.Body.String())
	}
	// The hub stores the body as a markdown document, so it has to arrive marked as one.
	if ct := res.Header.Get("Content-Type"); ct != "text/markdown; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/markdown; charset=utf-8")
	}
	if body := rec.Body.String(); body != content.Skill() {
		// Lengths alone say a mismatch happened but not which one: a lost trailing newline
		// and a rewritten document are the same two numbers.
		t.Errorf("served skill is not the embedded one:\n served: %q\nembedded: %q",
			firstLines(body, 3), firstLines(content.Skill(), 3))
	}

	// Nothing above the document is listable: the directory would otherwise advertise
	// what the plugin embeds.
	req = httptest.NewRequest(http.MethodGet, "/skills/usage", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("GET /skills/usage = %d, want %d", rec.Result().StatusCode, http.StatusNotFound)
	}
}

// TestServerMCPRoutesToHandler checks the other side of the /mcp route: once a
// handler is configured it receives the request, whatever the method — the MCP
// streamable-HTTP transport uses GET, POST and DELETE on one path.
func TestServerMCPRoutesToHandler(t *testing.T) {
	reached := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	h := New(Config{
		ManifestJSON: memory.ManifestJSON,
		UI:           testUI(),
		MCP:          reached,
		Version:      "0.1.0",
	})

	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/mcp", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Result().StatusCode != http.StatusAccepted {
				t.Fatalf("status = %d, want %d (body %q)", rec.Result().StatusCode, http.StatusAccepted, rec.Body.String())
			}
		})
	}
}

// TestServerWithoutUI checks that a server built without a UI bundle still
// serves the manifest and health check instead of panicking on a nil fs.FS. The
// same holds for a server without a skill tree: nothing is served under
// /skills/ rather than something half-embedded.
func TestServerWithoutUI(t *testing.T) {
	h := New(Config{ManifestJSON: memory.ManifestJSON, Version: "0.1.0"})

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Result().StatusCode, http.StatusOK)
	}

	req = httptest.NewRequest(http.MethodGet, "/ui/index.js", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("status for /ui/index.js = %d, want %d", rec.Result().StatusCode, http.StatusNotFound)
	}

	req = httptest.NewRequest(http.MethodGet, "/skills/usage/SKILL.md", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("status for /skills/usage/SKILL.md = %d, want %d", rec.Result().StatusCode, http.StatusNotFound)
	}
}

// TestServerMountsEveryAPIRoute walks the API's routes through the real mux. The console
// reaches them as /api/v1/plugins/memory/api/<rest>, which the hub proxy delivers here as
// api.basePath + "/" + rest — so the mount, and not only the route behind it, is what the
// console's request depends on. Mounting one route and not the next is the failure this
// catches, and every route answers the same way to a request with no credential behind it:
// the API's own refusal, which is the proof the request reached the API and not the mux's 404.
func TestServerMountsEveryAPIRoute(t *testing.T) {
	// The patterns internal/api registers, spelled out a second time as the paths a caller
	// actually asks for — the same deal as the mount paths in manifest_routes.go: patterns are
	// read as literals on one side and checked as paths on the other.
	const (
		credentialHeader = "X-Ainsel-Credential"
		contextHeader    = "X-Ainsel-Context"
	)
	h := New(Config{
		ManifestJSON: memory.ManifestJSON,
		Version:      "0.1.0",
		API:          api.NewMemory(nil, nil, nil, nil),
	})

	for _, target := range []string{
		"/api/memories?agent=a-1",
		"/api/summaries",
		"/api/invocations/inv-1/activity",
		"/api/personas/p-1/summary",
	} {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set(credentialHeader, "tok-caller")
			req.Header.Set(contextHeader, "e30") // an empty caller object: the check is the mount
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			// No visibility checker is mounted, so a request that got this far is refused for
			// the reason the checker refuses it — and not with the mux's plain 404.
			if res := rec.Result(); res.StatusCode == http.StatusNotFound {
				t.Fatalf("GET %s is 404: the route is not mounted under %q", target, "/api")
			}
			if rec.Body.String() == "" {
				t.Fatalf("status %d with an empty body: the API never answered", rec.Result().StatusCode)
			}
			if ct := rec.Result().Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want the API's JSON answer", ct)
			}
		})
	}

	// A path under the mount with no route behind it is the API's own 404 — the mount does not
	// fall through to anything else, and lists nothing.
	req := httptest.NewRequest(http.MethodGet, "/api/nope", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/nope = %d, want %d", rec.Result().StatusCode, http.StatusNotFound)
	}

	// The API is read-only: the console's views are reads, and a plugin with no write route
	// does not accept one.
	req = httptest.NewRequest(http.MethodPost, "/api/memories", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /api/memories = %d, want %d", rec.Result().StatusCode, http.StatusMethodNotAllowed)
	}
}

// TestServerMountsSetupRoutes checks the two mounts under one prefix keep their
// lanes: the read-only API still answers its routes as GET-only, the setup prefix
// takes POSTs (which the API mount refuses by design), and a path under neither is
// still a 404.
func TestServerMountsSetupRoutes(t *testing.T) {
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	h := New(Config{
		ManifestJSON: memory.ManifestJSON,
		Version:      "0.1.0",
		API:          api.NewMemory(nil, nil, nil, nil),
		Setup:        api.NewSetup(nil, store, nil, nil, nil, nil),
	})

	// A POST under /api/setup/ reaches the setup handler — not the API mount's 405.
	// The empty caller above is refused by the admin gate, which is the setup handler
	// answering: the API mount never accepts POST at all.
	req := httptest.NewRequest(http.MethodPost, "/api/setup/plan", strings.NewReader(`{"agentIds":["a-1"]}`))
	req.Header.Set("X-Ainsel-Credential", "tok-caller")
	req.Header.Set("X-Ainsel-Context", "e30")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusForbidden {
		t.Fatalf("POST /api/setup/plan = %d, want the setup handler's 403", rec.Result().StatusCode)
	}

	// A GET under /api/ that is not under /api/setup/ still belongs to the read-only
	// API: the setup mount must not swallow it.
	req = httptest.NewRequest(http.MethodGet, "/api/memories?agent=a-1", nil)
	req.Header.Set("X-Ainsel-Credential", "tok-caller")
	req.Header.Set("X-Ainsel-Context", "e30")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode == http.StatusNotFound {
		t.Fatal("GET /api/memories is 404: the setup mount swallowed the API route")
	}

	// And the setup handler is not mounted over the whole prefix: a path it has no
	// route for is its own 404, not the API's.
	req = httptest.NewRequest(http.MethodGet, "/api/setup/nope", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("GET /api/setup/nope = %d, want 404", rec.Result().StatusCode)
	}
}

// firstLines renders the opening of a body for a failure message, so a mismatch shows the
// text that differs rather than only that the lengths do.
func firstLines(s string, n int) string {
	out := strings.SplitN(s, "\n", n+1)
	if len(out) > n {
		out = out[:n]
	}
	return strings.Join(out, "\n")
}

// TestServerRoutesPutAndDeleteToSetup: the settings PUT and the dreaming DELETE are
// the wizard's writes, so they must reach the setup handler rather than 404.
func TestServerRoutesPutAndDeleteToSetup(t *testing.T) {
	var seen []string
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
	})
	h := New(Config{ManifestJSON: memory.ManifestJSON, Version: "0.1.0", Setup: stub})
	for _, c := range [][2]string{{http.MethodDelete, "/api/setup/dreaming/a-1"}, {http.MethodPut, "/api/setup/settings"}} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c[0], c[1], nil))
	}
	want := []string{"DELETE /api/setup/dreaming/a-1", "PUT /api/setup/settings"}
	if !slices.Equal(seen, want) {
		t.Errorf("setup handler saw %v, want %v", seen, want)
	}
}
