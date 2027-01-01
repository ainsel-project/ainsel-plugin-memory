package mcp

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/api"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// setupRouteExempt are the admin routes with no MCP tool, each with the reason. Anything
// else under /api/setup must be in setupRouteTools.
var setupRouteExempt = map[string]string{
	// The install wizard is an interactive plan → apply flow over the hub's agents, with
	// its own repair and remove actions. It is tracked separately; memory for all
	// (update_settings) is the MCP way to give agents memory.
	"GET /api/setup/options":                    "install wizard",
	"POST /api/setup/plan":                      "install wizard",
	"POST /api/setup/apply":                     "install wizard",
	"GET /api/setup/installs":                   "install wizard",
	"POST /api/setup/installs/{agentId}/repair": "install wizard",
	"POST /api/setup/installs/{agentId}/remove": "install wizard",
	"GET /api/setup/dreaming/status/ws":         "a push channel for the console; get_dreaming_status is its read",
	"/api/setup/settings":                       "the unavailable fallback for a plugin without a settings store",
	"/api/setup/eligibility":                    "the unavailable fallback for a plugin without a settings store",
}

// TestEveryAdminRouteHasAnMCPTool is the platform rule that every API route is also an MCP
// tool, for the admin routes: it reads the routes out of internal/api's source, so a route
// added there without a tool (or a stated reason) fails here.
func TestEveryAdminRouteHasAnMCPTool(t *testing.T) {
	routePattern := regexp.MustCompile(`"((?:(?:GET|POST|PUT|DELETE) )?/api/setup/[^"]*)"`)
	found := map[string]bool{}
	for _, file := range []string{"../api/setup.go", "../api/dreaming_ws.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range routePattern.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = true
		}
	}
	if len(found) < len(setupRouteTools) {
		t.Fatalf("found only %d routes in internal/api: %v — has the route syntax changed?", len(found), found)
	}
	for route := range found {
		if _, ok := setupRouteTools[route]; ok {
			continue
		}
		if _, ok := setupRouteExempt[route]; !ok {
			t.Errorf("%s has no MCP tool: add one to setupRouteTools, or a reason to setupRouteExempt", route)
		}
	}
	for route := range setupRouteTools {
		if !found[route] {
			t.Errorf("setupRouteTools names %s, which internal/api no longer serves", route)
		}
	}

	listed := map[string]bool{}
	for _, name := range allToolNames {
		listed[name] = true
	}
	for route, tool := range setupRouteTools {
		if !listed[tool] {
			t.Errorf("%s's tool %s is not registered", route, tool)
		}
	}
}

// replayed is what a fake setup handler saw of one replayed request.
type replayed struct {
	method, path, query string
	body                map[string]any
	credential          string
	caller              hub.Caller
}

// fakeSetup records the request a tool replays and answers with status and body.
func fakeSetup(status int, answer string) (http.Handler, func() replayed) {
	var mu sync.Mutex
	var last replayed
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		last = replayed{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, credential: r.Header.Get("X-Ainsel-Credential")}
		if raw, err := io.ReadAll(r.Body); err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &last.body)
		}
		if decoded, err := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Ainsel-Context")); err == nil {
			_ = json.Unmarshal(decoded, &last.caller)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	})
	return h, func() replayed { mu.Lock(); defer mu.Unlock(); return last }
}

func serveSetupTools(t *testing.T, setupHandler http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(NewHandler("0.1.0", userResolver(), nil, nil, nil, nil, nil, nil, WithSetup(setupHandler)))
	t.Cleanup(srv.Close)
	return srv.URL
}

var asOperator = http.Header{"X-Ainsel-Credential": []string{"cred-op"}}

func toolText(t *testing.T, raw json.RawMessage) (string, bool) {
	t.Helper()
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || len(result.Content) == 0 {
		t.Fatalf("decode tool result %s: %v", raw, err)
	}
	return result.Content[0].Text, result.IsError
}

func TestAdminToolsReplayTheirRoutesAsTheCaller(t *testing.T) {
	cases := []struct {
		tool     string
		args     map[string]any
		method   string
		path     string
		query    string
		wantBody map[string]any
	}{
		{tool: toolGetSettings, method: "GET", path: "/api/setup/settings"},
		{tool: toolGetDreamingStatus, method: "GET", path: "/api/setup/dreaming/status"},
		{tool: toolGetEligibility, method: "GET", path: "/api/setup/eligibility"},
		{tool: toolGetDreamingMetrics, args: map[string]any{"days": 7}, method: "GET", path: "/api/setup/dreaming/metrics", query: "days=7"},
		{tool: toolRunDreaming, method: "POST", path: "/api/setup/dreaming/run", wantBody: nil},
		{tool: toolRunDreaming, args: map[string]any{"agent": "a-1"}, method: "POST", path: "/api/setup/dreaming/run", wantBody: map[string]any{"agentId": "a-1"}},
		{
			tool:     toolUpdateSettings,
			args:     map[string]any{"memory_all": true, "exclude_add": []string{"a-2"}, "start_weekday": 3},
			method:   "PUT",
			path:     "/api/setup/settings",
			wantBody: map[string]any{"memoryAll": true, "excludeAdd": []any{"a-2"}, "startWeekday": float64(3)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			h, last := fakeSetup(http.StatusOK, `{"ok":true}`)
			url := serveSetupTools(t, h)
			msg := callWith(t, asOperator, url, 1, "tools/call", map[string]any{"name": tc.tool, "arguments": tc.args})
			if text, isErr := toolText(t, msg.Result); isErr || text != `{"ok":true}` {
				t.Fatalf("result %q (error %v), want the route's answer", text, isErr)
			}
			got := last()
			if got.method != tc.method || got.path != tc.path || got.query != tc.query {
				t.Errorf("replayed %s %s?%s, want %s %s?%s", got.method, got.path, got.query, tc.method, tc.path, tc.query)
			}
			if got.credential != "cred-op" || got.caller.Sub != "user:operator" || got.caller.Kind != "user" {
				t.Errorf("replayed as %+v with credential %q, want the MCP caller and its own credential", got.caller, got.credential)
			}
			if tc.wantBody != nil {
				gotJSON, _ := json.Marshal(got.body)
				wantJSON, _ := json.Marshal(tc.wantBody)
				if string(gotJSON) != string(wantJSON) {
					t.Errorf("body %s, want only the given fields %s", gotJSON, wantJSON)
				}
			}
		})
	}
}

func TestAdminToolsAnswerTheRoutesRefusal(t *testing.T) {
	h, _ := fakeSetup(http.StatusForbidden, `{"error":"admin only"}`)
	url := serveSetupTools(t, h)
	msg := callWith(t, asOperator, url, 1, "tools/call", map[string]any{"name": toolGetSettings})
	if text, isErr := toolText(t, msg.Result); !isErr || text != "admin only" {
		t.Errorf("result %q (error %v), want the route's own refusal", text, isErr)
	}

	msg = callWith(t, asOperator, url, 2, "tools/call", map[string]any{"name": toolUpdateSettings})
	if text, isErr := toolText(t, msg.Result); !isErr || !strings.Contains(text, "at least one") {
		t.Errorf("empty update: %q (error %v), want a refusal before anything is sent", text, isErr)
	}
}

// TestUpdateSettingsKeepsTheKeyWriteOnly runs against the real setup routes: an admin sets
// the dreaming key through MCP, and neither that answer nor a later read carries it.
func TestUpdateSettingsKeepsTheKeyWriteOnly(t *testing.T) {
	dir := t.TempDir()
	installs, err := setup.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	binds, err := dream.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = installs.Close(); _ = binds.Close(); _ = set.Close() })
	box, err := secret.FromEnv(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	setupHandler := api.NewSetup(nil, installs, binds, set, &api.Dreaming{Box: box}, nil)

	admin := fakeResolver{caller: hub.Caller{PluginID: "memory", Kind: "user", Sub: "user:admin", IsAdmin: true}, ok: true}
	srv := httptest.NewServer(NewHandler("0.1.0", admin, nil, nil, nil, nil, nil, nil, WithSetup(setupHandler)))
	t.Cleanup(srv.Close)

	const key = "sk-very-secret-dreaming-key"
	msg := callWith(t, asOperator, srv.URL, 1, "tools/call", map[string]any{
		"name": toolUpdateSettings, "arguments": map[string]any{"api_key": key, "provider": "openai", "max_output_tokens": 32768},
	})
	text, isErr := toolText(t, msg.Result)
	if isErr {
		t.Fatalf("update_settings refused: %s", text)
	}
	if strings.Contains(text, key) || !strings.Contains(text, `"keySet":true`) {
		t.Errorf("update answer %s: want keySet true and no key", text)
	}
	if !strings.Contains(text, `"maxOutputTokens":32768`) {
		t.Errorf("update answer %s: want the output limit", text)
	}

	msg = callWith(t, asOperator, srv.URL, 2, "tools/call", map[string]any{"name": toolGetSettings})
	text, _ = toolText(t, msg.Result)
	if strings.Contains(text, key) || !strings.Contains(text, `"provider":"openai"`) {
		t.Errorf("read answer %s: want the stored provider and no key", text)
	}

	// A user who is not an admin is refused by the route itself.
	srv2 := httptest.NewServer(NewHandler("0.1.0", userResolver(), nil, nil, nil, nil, nil, nil, WithSetup(setupHandler)))
	t.Cleanup(srv2.Close)
	msg = callWith(t, asOperator, srv2.URL, 3, "tools/call", map[string]any{"name": toolGetSettings})
	if text, isErr := toolText(t, msg.Result); !isErr || text != "admin only" {
		t.Errorf("non-admin: %q (error %v), want the route's admin only", text, isErr)
	}
}
