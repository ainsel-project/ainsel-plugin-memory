package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/caller"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// The tools the plugin registers, by name, as a test wants them: sorted, because the
// endpoint's listing is compared as a set rather than in the order a transport emits them.
var (
	// agentToolsWant are the eight tools (memory and dream) an agent may see and call.
	agentToolsWant = []string{
		"add_memory", "delete_memories", "get_dream_context", "list_dream_memories",
		"list_memories", "merge_memories", "search_memories", "update_memory",
	}

	// operatorReadToolsWant are the three read-only views over another agent's memory: the
	// tools that take an agent and ask the visibility check about it.
	operatorReadToolsWant = []string{"get_memory_activity", "list_agent_memories", "search_agent_memories"}

	// operatorToolsWant are the three read-only views an operator may see and call, and the
	// six admin tools (which their routes refuse to anybody but an admin).
	operatorToolsWant = []string{
		"get_dreaming_metrics", "get_dreaming_status", "get_eligibility", "get_memory_activity",
		"get_settings", "list_agent_memories", "run_dreaming", "search_agent_memories", "update_settings",
	}

	// allToolNames are both audiences together, in the sorted order a listing is compared
	// in: what the hub's lister is shown, and what a caller the plugin could not resolve is
	// shown rather than nothing.
	allToolNames = []string{
		"add_memory", "delete_memories", "get_dream_context", "get_dreaming_metrics",
		"get_dreaming_status", "get_eligibility", "get_memory_activity", "get_settings",
		"list_agent_memories", "list_dream_memories", "list_memories", "merge_memories",
		"run_dreaming", "search_agent_memories", "search_memories", "update_memory", "update_settings",
	}
)

// userResolver answers with an operator in front of a console — the caller kind that may
// neither see nor call an agent's tool.
func userResolver() caller.Resolver {
	return fakeResolver{caller: hub.Caller{
		PluginID: "memory",
		Kind:     "user",
		Sub:      "user:operator",
		Username: "operator",
	}, ok: true}
}

// pluginResolver answers with the hub's own identity: the kind the hub's aggregator lists
// a plugin's tools with, on the plugin's background credential.
func pluginResolver() caller.Resolver {
	return fakeResolver{caller: hub.Caller{
		PluginID: "memory",
		Kind:     "plugin",
		Sub:      "plugin:memory",
	}, ok: true}
}

// listedTools asks the endpoint what it offers to this caller and returns the names,
// sorted, so a test compares sets rather than the order a transport happens to emit them.
func listedTools(t *testing.T, url string) []string {
	t.Helper()

	var listed struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	callResult(t, url, 2, "tools/list", map[string]any{}, &listed)

	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

// sameNames compares two sorted name lists.
func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// -- who the endpoint shows which tool to -------------------------------------------

// TestToolsAreFilteredByCallerKind is the audience boundary: what a caller is offered.
//
// It is a filter and not a separate server, because the hub's aggregator lists a plugin's
// tools with the plugin's own background identity and applies the manifest's mcp.audience
// itself — a plugin that answered the hub's list with nothing would look to every agent
// like a plugin with no tools at all. So the tools are all registered, and which of them
// one caller sees is decided here, per caller.
func TestToolsAreFilteredByCallerKind(t *testing.T) {
	tests := []struct {
		name     string
		resolver caller.Resolver
		want     []string
	}{
		{
			// An agent gets the three memory tools, and not the operator's: an agent has no
			// say over another agent's memory.
			name:     "an agent sees the agent tools",
			resolver: agentResolver(),
			want:     agentToolsWant,
		},
		{
			// The hub's lister is not a caller with an audience of its own: hiding the
			// agent tools from it would take them out of every agent's tool list.
			name:     "the hub sees every tool",
			resolver: pluginResolver(),
			want:     allToolNames,
		},
		{
			// An operator gets the three read-only views over the agents the hub says they
			// may read, and never an agent's tool: memories are read, never written or
			// forgotten, from either side of the console.
			name:     "an operator sees the operator tools",
			resolver: userResolver(),
			want:     operatorToolsWant,
		},
		{
			// A kind the plugin does not know is not a kind it opens anything for. The
			// hub defines user, agent and plugin; anything else is answered as the
			// least-privileged caller it can be, not as the most.
			name:     "an unknown kind sees nothing",
			resolver: fakeResolver{caller: hub.Caller{Kind: "service", Sub: "service:thing"}, ok: true},
			want:     nil,
		},
		{
			// Standalone, and to the hub's health-checking lister when the hub left
			// nothing: the endpoint still answers tools/list, with everything. A list
			// that needs a caller first would make the plugin look broken to anything
			// that only wants to know what it offers.
			name:     "no caller at all sees every tool",
			resolver: nil,
			want:     allToolNames,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := serveTools(t, tt.resolver, nil, nil)

			got := listedTools(t, url)
			if len(tt.want) == 0 {
				if len(got) != 0 {
					t.Errorf("tools/list returned %v, want no tools", got)
				}
				return
			}
			if !sameNames(got, tt.want) {
				t.Errorf("tools/list returned %v, want %v", got, tt.want)
			}
		})
	}
}

// TestTheAudienceComesFromTheHubNotFromAHeader runs the filter over the path a real agent
// or operator arrives by: no context header, just a credential, which the resolver asks
// the hub about. The kind that decides the audience is the hub's answer, and the answer is
// asked for with the caller's own credential — never the plugin's.
func TestTheAudienceComesFromTheHubNotFromAHeader(t *testing.T) {
	tests := []struct {
		name   string
		caller hub.Caller
		want   []string
	}{
		{
			"an agent credential lists the agent tools",
			hub.Caller{PluginID: "memory", Kind: "agent", Sub: "agent:a-refiner"},
			agentToolsWant,
		},
		{
			"an operator credential lists the operator tools",
			hub.Caller{PluginID: "memory", Kind: "user", Sub: "user:operator", Username: "operator"},
			operatorToolsWant,
		},
		{
			"the plugin's own credential lists every tool",
			hub.Caller{PluginID: "memory", Kind: "plugin", Sub: "plugin:memory"},
			allToolNames,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var askedWith string
			hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/plugin-context" {
					http.NotFound(w, r)
					return
				}
				askedWith = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tt.caller)
			}))
			t.Cleanup(hubSrv.Close)

			url := serveTools(t, caller.New(hub.NewClient(hubSrv.URL)), nil, nil)

			header := http.Header{}
			header.Set("X-Ainsel-Credential", "tok-operator")
			var listed struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			}
			msg := callWith(t, header, url, 2, "tools/list", map[string]any{})
			if err := json.Unmarshal(msg.Result, &listed); err != nil {
				t.Fatalf("decode tools/list: %v", err)
			}
			got := make([]string, 0, len(listed.Tools))
			for _, tool := range listed.Tools {
				got = append(got, tool.Name)
			}
			sort.Strings(got)

			if tt.want == nil {
				if len(got) != 0 {
					t.Fatalf("tools/list returned %v, want no tools", got)
				}
			} else if !sameNames(got, tt.want) {
				t.Errorf("tools/list returned %v, want %v", got, tt.want)
			}
			// The identity behind the answer is the caller's, all the way to the hub.
			if askedWith != "Bearer tok-operator" {
				t.Errorf("the hub was asked with %q, want the caller's own credential", askedWith)
			}
		})
	}
}

// -- who may call what ------------------------------------------------------------

// TestAUserCannotCallAnAgentTool is review focus 6: an operator must neither see an agent's
// tool nor reach it. The filter answers both sides — a tool that is not visible to a caller
// is not callable by them either — so this checks the call and not only the list.
func TestAUserCannotCallAnAgentTool(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveTools(t, userResolver(), mem0Srv.client(), log)

	for _, tool := range []string{"add_memory", "search_memories", "list_memories"} {
		msg := rpcWith(t, nil, url, 3, "tools/call", map[string]any{
			"name":      tool,
			"arguments": map[string]any{"content": "the build runs on tuesdays", "query": "build day"},
		})
		switch {
		case msg.Error != nil:
			t.Logf("%s: refused as a jsonrpc error: %d %s", tool, msg.Error.Code, msg.Error.Message)
		case len(msg.Result) > 0 && strings.Contains(string(msg.Result), `"isError":true`):
			t.Logf("%s: refused as a tool error: %s", tool, toolErrorText(t, msg.Result))
		default:
			t.Errorf("%s: an operator's tools/call succeeded: %s", tool, msg.Result)
		}
	}

	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests from an operator, want none", n)
	}
	// There is no agent to file an operator's refused call under, and nothing was called.
	if entries := rows(t, log, "a-refiner"); len(entries) != 0 {
		t.Errorf("log holds %d rows for an operator's refused calls: %+v", len(entries), entries)
	}
}

// TestTheHandlerRefusesACallerTheFilterLetThrough is the second half of the boundary. The
// plugin kind is shown every tool — the hub's aggregator needs them — so a tools/call from
// that caller passes the filter and reaches the handler, which is where the kind is checked
// again. A tool whose only guard was its visibility would be one refactor away from
// answering a caller it was never meant to answer.
func TestTheHandlerRefusesACallerTheFilterLetThrough(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveTools(t, pluginResolver(), mem0Srv.client(), log)

	got := toolErrorText(t, callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"}))
	if got != "tool not available for this caller" {
		t.Errorf("tool error = %q, want the refusal naming the caller's kind", got)
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none", n)
	}
	if entries := rows(t, log, "a-refiner"); len(entries) != 0 {
		t.Errorf("log holds %d rows for a call that was never an agent's: %+v", len(entries), entries)
	}
}
