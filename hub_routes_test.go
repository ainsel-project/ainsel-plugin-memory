package memory_test

// Every hub route this plugin calls is checked here against the hub's own plugin route
// table, and the permission that table asks for is checked against the permissions the
// shipped manifest declares. The two checks together are what issue #20 was missing.
//
// The hub authorises a plugin call twice: the route gate (services/hub/internal/api/
// plugin_routes.go) answers first, from a static path→permission table, and the handler
// answers after it, per resource. Until the hub carried ainsel#355, the gate sent every
// write under /api/v1/skills to skills:write — the assignment routes among them — while
// the handler authorised an assignment as the agent write it is (requireAgentWrite). The
// gate answered first, so a plugin approved for exactly this manifest's permissions —
// which declares agents:write and skills:read, and must never declare skills:write — was
// refused every grant with a 403 before the handler ran, and no agent ever received
// memory-usage. Nothing in this repository could notice: the plugin's calls were correct,
// and the manifest's list was correct, and only the pair of them together was wrong.
//
// So the pair is checked together, statically, from the source: the paths are read out of
// the calls themselves (a path invented in a test would prove nothing about the calls the
// plugin actually makes), and the required permission comes from a copy of the hub's
// table. A call to a route whose permission the manifest does not declare — or a manifest
// that drops a permission a call still makes — fails here rather than on a running hub,
// where the only sign of it is a 403 in a pod log.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	memory "github.com/ainsel-project/ainsel-plugin-memory"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/manifest"
)

// hubRoute is the hub's routeRule. prefix and sub are matched the hub matches them, and
// the two permissions are what a read and a write of a matching path cost. An empty
// writePerm means the route is read-only for plugins; alwaysAllow is plugin-context.
type hubRoute struct {
	prefix      string
	sub         string
	readPerm    string
	writePerm   string
	alwaysAllow bool
}

// matches is the hub's routeRule.matches, copied: a rule with a sub covers only paths
// that carry that segment *below* the prefix's own segment, so a skill whose own id is
// "assignments" stays under the collection's rule. First match wins, so order matters.
func (r hubRoute) matches(path string) bool {
	if path != r.prefix && !strings.HasPrefix(path, r.prefix+"/") {
		return false
	}
	if r.sub == "" {
		return true
	}
	for _, seg := range strings.Split(strings.Trim(strings.TrimPrefix(path, r.prefix), "/"), "/")[1:] {
		if seg == r.sub {
			return true
		}
	}
	return false
}

// hubRoutes is the hub's routeRules as of ainsel f610c3d (the merge of ainsel#355), which
// is the revision this plugin's skill grant needs and the revision release v0.3.0 carries.
// Only the prefixes this plugin can reach are copied; the table's order is kept, and the
// assignment rule sits before the collection rule exactly as it does in the hub, because
// that ordering is the whole of the fix.
var hubRoutes = []hubRoute{
	{prefix: "/api/v1/plugin-context", readPerm: "", writePerm: "", alwaysAllow: true},
	{prefix: "/api/v1/agents", readPerm: "agents:read", writePerm: "agents:write"},
	{prefix: "/api/v1/agent-images", readPerm: "agent-images:read", writePerm: "agent-images:write"},
	{prefix: "/api/v1/triggers", readPerm: "triggers:read", writePerm: "triggers:write"},
	{prefix: "/api/v1/cron-triggers", readPerm: "triggers:read", writePerm: "triggers:write"},
	{prefix: "/api/v1/personas", readPerm: "personas:read", writePerm: "personas:write"},
	{prefix: "/api/v1/skills", sub: "assignments", readPerm: "skills:read", writePerm: "agents:write"},
	{prefix: "/api/v1/skills", readPerm: "skills:read", writePerm: "skills:write"},
	{prefix: "/api/v1/invocations", readPerm: "invocations:read", writePerm: ""},
	{prefix: "/api/v1/observability", readPerm: "observability:read", writePerm: ""},
}

// hubRoutesBefore355 is the same table as the hub answered with before ainsel#355: one
// rule for the whole /api/v1/skills collection, assignments among them, costing
// skills:write on a write. It is kept to pin what the minimum hub revision is a minimum
// *for* — see TestSkillGrantNeedsTheFixedHub.
var hubRoutesBefore355 = []hubRoute{
	{prefix: "/api/v1/plugin-context", readPerm: "", writePerm: "", alwaysAllow: true},
	{prefix: "/api/v1/agents", readPerm: "agents:read", writePerm: "agents:write"},
	{prefix: "/api/v1/agent-images", readPerm: "agent-images:read", writePerm: "agent-images:write"},
	{prefix: "/api/v1/triggers", readPerm: "triggers:read", writePerm: "triggers:write"},
	{prefix: "/api/v1/cron-triggers", readPerm: "triggers:read", writePerm: "triggers:write"},
	{prefix: "/api/v1/personas", readPerm: "personas:read", writePerm: "personas:write"},
	{prefix: "/api/v1/skills", readPerm: "skills:read", writePerm: "skills:write"},
	{prefix: "/api/v1/invocations", readPerm: "invocations:read", writePerm: ""},
	{prefix: "/api/v1/observability", readPerm: "observability:read", writePerm: ""},
}

// hubRoutePerm is the hub's RoutePermission for the two cases this plugin can be in: a
// read (GET/HEAD) and a write (everything else, which the hub treats alike).
func hubRoutePerm(rules []hubRoute, method, path string) (perm string, always, ok bool) {
	isRead := method == "GET" || method == "HEAD"
	for _, r := range rules {
		if !r.matches(path) {
			continue
		}
		if r.alwaysAllow {
			if isRead || (method == "POST" && path == r.prefix+"/visible") {
				return "", true, true
			}
			return "", false, false
		}
		if isRead {
			return r.readPerm, false, r.readPerm != ""
		}
		return r.writePerm, false, r.writePerm != ""
	}
	return "", false, false
}

// hubCall is one call the plugin makes to the hub: the verb the client helper names, the
// path it names, and where in this repository the call is written.
type hubCall struct {
	method string
	path   string
	where  string
}

// helperMethods are the client's four verbs. Every hub request this plugin makes goes
// through one of them, which is what makes the source the complete list.
var helperMethods = map[string]string{
	"GetJSON":    "GET",
	"PostJSON":   "POST",
	"PutJSON":    "PUT",
	"DeleteJSON": "DELETE",
}

// TestEveryHubCallIsPaidForByTheManifest is the drift guard: for each hub path the plugin
// actually calls, the permission the hub's route table asks for has to be one the shipped
// manifest declares.
func TestEveryHubCallIsPaidForByTheManifest(t *testing.T) {
	manifestPermissions := shippedPermissions(t)
	calls := hubCalls(t)
	if len(calls) == 0 {
		t.Fatal("no hub calls found in the source: the guard is reading nothing, so it can fail nothing")
	}

	// The guard is only worth having while it sees the grant. A rename of the helper, or
	// the assignment path built somewhere it cannot follow, would otherwise leave it
	// quietly green over the exact route issue #20 broke on.
	if !slices.ContainsFunc(calls, func(c hubCall) bool {
		return c.method == "PUT" && c.path == skillAssignmentPathTemplate
	}) {
		t.Error("no PUT of a skill assignment found in the source: the grant is not being checked")
	}
	if !slices.ContainsFunc(calls, func(c hubCall) bool {
		return c.method == "DELETE" && c.path == skillAssignmentPathTemplate
	}) {
		t.Error("no DELETE of a skill assignment found in the source: the ungrant is not being checked")
	}

	seen := map[string]bool{}
	for _, c := range calls {
		key := c.method + " " + c.path
		if seen[key] {
			continue
		}
		seen[key] = true

		perm, always, ok := hubRoutePerm(hubRoutes, c.method, c.path)
		if !ok {
			t.Errorf("%s is not a route the hub opens to plugins (%s): the call would be denied outright", key, c.where)
			continue
		}
		if always {
			continue
		}
		if !slices.Contains(manifestPermissions, perm) {
			t.Errorf("%s needs %q from the hub's route table, which the manifest does not declare (%s); the hub refuses it with a 403 before its handler runs",
				key, perm, c.where)
		}
	}
}

// skillAssignmentPathTemplate is the grant route as this test reads it out of the source:
// the two path segments the hub fills in arrive as placeholders.
const skillAssignmentPathTemplate = "/api/v1/skills/{id}/assignments/{id}"

// TestSkillGrantNeedsTheFixedHub pins the two halves of the minimum hub revision the
// README names. On the hub as of ainsel#355 an assignment costs agents:write, which the
// manifest declares, so a plugin approved for exactly its own permissions can grant and
// take back memory-usage. On the hub before it the same call costs skills:write, which
// the manifest must never declare — so against such a hub every grant is refused, and the
// fix there is the hub revision, not the approval.
func TestSkillGrantNeedsTheFixedHub(t *testing.T) {
	permissions := shippedPermissions(t)

	if slices.Contains(permissions, "skills:write") {
		t.Error(`the manifest declares "skills:write": a grant is an agent write, and this permission would let the plugin edit or delete every skill in the hub`)
	}
	if !slices.Contains(permissions, "agents:write") {
		t.Error(`the manifest does not declare "agents:write": the hub authorises a skill assignment as a write on the agent, so the grant would be refused`)
	}

	for _, method := range []string{"PUT", "DELETE"} {
		if perm, _, ok := hubRoutePerm(hubRoutes, method, skillAssignmentPathTemplate); !ok || perm != "agents:write" {
			t.Errorf("hub route table: %s of a skill assignment = %q (open %v), want %q", method, perm, ok, "agents:write")
		}
	}
	// Reading assignments stays about the skill, which is why the plugin's skills:read is
	// what the plan's existence check pays for.
	if perm, _, ok := hubRoutePerm(hubRoutes, "GET", "/api/v1/skills/{id}"); !ok || perm != "skills:read" {
		t.Errorf(`hub route table: GET of a skill = %q (open %v), want "skills:read"`, perm, ok)
	}

	for _, method := range []string{"PUT", "DELETE"} {
		perm, _, ok := hubRoutePerm(hubRoutesBefore355, method, skillAssignmentPathTemplate)
		if !ok || perm != "skills:write" {
			t.Fatalf("pre-#355 route table: %s of a skill assignment = %q (open %v), want %q — the table this test exists to remember",
				method, perm, ok, "skills:write")
		}
		if slices.Contains(shippedPermissions(t), perm) {
			t.Errorf("pre-#355 route table: %s of a skill assignment costs %q, which the manifest declares — so this test no longer says anything about the minimum hub revision", method, perm)
		}
	}
}

// shippedPermissions are the permissions the manifest in this repository ships with, as
// the hub reads them at install time.
func shippedPermissions(t *testing.T) []string {
	t.Helper()
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		t.Fatalf("Parse(shipped manifest) = %v, want the shipped manifest to parse", err)
	}
	return m.Permissions
}

// hubCalls reads every hub call out of the plugin's own source: each call to one of the
// client's four verbs, with its path resolved as far as the source states it.
//
// A path built from a literal and a value the compiler cannot know —
// "/api/v1/skills/" + url.PathEscape(skillID) + "/assignments/" + url.PathEscape(agentID)
// — is read with the unknown parts as {id}, which is what the route table matches on
// anyway: it decides by segment, not by value. A path this walk cannot place at all is an
// error rather than a skip, because a call the guard cannot see is a call nobody checked.
func hubCalls(t *testing.T) []hubCall {
	t.Helper()

	var calls []hubCall
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// ui/ holds the console bundle and chart/ the Helm chart; neither calls the hub.
			if name := d.Name(); name == "ui" || name == "chart" || name == "testdata" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(p) != ".go" || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		calls = append(calls, hubCallsIn(t, p)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walking the source for hub calls: %v", err)
	}
	return calls
}

// hubCallsIn parses one file and returns the hub calls it writes. Names are resolved in two
// scopes: package-level strings, because most paths are named once as a constant and called
// by name (a constant is exactly where a re-pointed path would show up), and the local
// assignments of the function making the call, because a path built from an escaped id is
// usually assembled a line above the call.
func hubCallsIn(t *testing.T, file string) []hubCall {
	t.Helper()

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}

	consts := map[string]string{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Values) != 1 || len(vs.Names) != 1 {
				continue
			}
			if s, ok := pathLiteral(vs.Values[0], consts); ok {
				consts[vs.Names[0].Name] = s
			}
		}
	}
	// A path assembled by a helper of its own — the grant route is one — is read from the
	// single expression that helper returns, so the call site still names a route.
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Type.Results == nil || len(fn.Type.Results.List) != 1 || len(fn.Body.List) != 1 {
			continue
		}
		ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(ret.Results) != 1 {
			continue
		}
		if s, ok := pathLiteral(ret.Results[0], consts); ok && strings.HasPrefix(s, "/api/v1/") {
			consts[fn.Name.Name] = s
		}
	}

	// One pass per function, so a name means the one assignment this function gave it
	// rather than the last one written anywhere in the file.
	var calls []hubCall
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		names := mapsOf(consts)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Lhs) == 1 && len(stmt.Rhs) == 1 {
					noteAssignment(names, stmt.Lhs[0], stmt.Rhs[0])
				}
			case *ast.DeclStmt:
				gen, ok := stmt.Decl.(*ast.GenDecl)
				if !ok || len(gen.Specs) != 1 {
					return true
				}
				vs, ok := gen.Specs[0].(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || len(vs.Values) != 1 {
					return true
				}
				noteAssignment(names, vs.Names[0], vs.Values[0])
			}
			return true
		})

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			method, ok := helperMethods[sel.Sel.Name]
			if !ok || len(call.Args) < 3 {
				return true
			}
			path, ok := pathLiteral(call.Args[2], names)
			if !ok {
				t.Errorf("%s: cannot read the hub path of %s — the guard cannot check a call it cannot place; state the path as a literal (or a name of literals) built from url-escaped segments",
					fset.Position(call.Pos()), sel.Sel.Name)
				return true
			}
			if !strings.HasPrefix(path, "/api/v1/") {
				// Not a hub route: a plugin-relative path, or something the walk mistook for
				// one. Only hub routes cost a permission.
				return true
			}
			calls = append(calls, hubCall{method: method, path: path, where: fset.Position(call.Pos()).String()})
			return true
		})
	}
	return calls
}

// mapsOf copies the package names so a function's locals cannot leak into the next one.
func mapsOf(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

// noteAssignment records a local name's path template, when the expression states one.
func noteAssignment(names map[string]string, lhs, rhs ast.Expr) {
	id, ok := lhs.(*ast.Ident)
	if !ok {
		return
	}
	if s, ok := pathLiteral(rhs, names); ok {
		names[id.Name] = s
	}
}

// pathLiteral evaluates an expression to a route template. Literals and names of them
// contribute their text; anything else (an escaped id, a function call) contributes "{id}",
// the segment the hub matches on without looking at. ok is false only when nothing in the
// expression is known text at all.
func pathLiteral(e ast.Expr, consts map[string]string) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		if err != nil {
			return "", false
		}
		return s, true
	case *ast.Ident:
		s, ok := consts[v.Name]
		return s, ok
	case *ast.CallExpr:
		// A path assembled by a helper in the same file: its own return is the route.
		if id, ok := v.Fun.(*ast.Ident); ok {
			if s, ok := consts[id.Name]; ok {
				return s, true
			}
		}
		return "", false
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		left, leftOK := pathLiteral(v.X, consts)
		right, rightOK := pathLiteral(v.Y, consts)
		if !leftOK && !rightOK {
			return "", false
		}
		return placeholder(left, leftOK) + placeholder(right, rightOK), true
	case *ast.ParenExpr:
		return pathLiteral(v.X, consts)
	}
	return "", false
}

// placeholder is the {id} an unknown segment arrives as: a known half keeps its text, an
// unknown half is one segment of whatever the hub is handed.
func placeholder(s string, known bool) string {
	if known {
		return s
	}
	return "{id}"
}
