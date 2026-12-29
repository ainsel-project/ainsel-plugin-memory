package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/caller"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// serveOperator puts the endpoint behind real HTTP with a visibility checker in it — the
// shape an operator's call arrives at: a user caller, a mem0 to read, a log to write, and a
// hub that says which agents this caller may see.
func serveOperator(t *testing.T, res caller.Resolver, mem *mem0.Client, log *activity.Store, vis visibility.Checker) string {
	t.Helper()

	srv := httptest.NewServer(NewHandler("0.1.0", res, mem, log, vis, nil, nil, nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

// serveVisible is the endpoint in front of an operator who may read a-target and nothing
// else — the case every read here is judged on.
func serveVisible(t *testing.T, mem *mem0.Client, log *activity.Store) string {
	t.Helper()
	return serveOperator(t, userResolver(), mem, log, visibility.AllowList{Agents: []string{"a-target"}})
}

// activityAnswer is what get_memory_activity comes back with.
type activityAnswer struct {
	Activity []struct {
		ID           int64     `json:"id"`
		Agent        string    `json:"agent"`
		InvocationID string    `json:"invocationId"`
		Tool         string    `json:"tool"`
		Text         string    `json:"text"`
		ResultCount  int       `json:"resultCount"`
		OK           bool      `json:"ok"`
		Error        string    `json:"error"`
		At           time.Time `json:"at"`
	} `json:"activity"`
}

// activityIn decodes a successful get_memory_activity answer.
func activityIn(t *testing.T, raw json.RawMessage) activityAnswer {
	t.Helper()

	var answer activityAnswer
	if err := json.Unmarshal([]byte(textContent(t, raw)), &answer); err != nil {
		t.Fatalf("decode activity answer: %v", err)
	}
	return answer
}

// seed writes a row directly, for the case where the log already holds the history a read
// is about — as opposed to the rows a tool call leaves behind.
func seed(t *testing.T, log *activity.Store, e activity.Entry) {
	t.Helper()

	if err := log.Record(context.Background(), e); err != nil {
		t.Fatalf("seed the log: %v", err)
	}
}

// -- the caller's own question: what may they see ---------------------------------------

// TestAnOperatorReadsNothingOfAnAgentTheyCannotSee is review focus 3: an operator asking
// about an agent they were not granted gets an empty result, not an error that says the
// agent exists — and not one request to mem0 either, because the read never happens.
//
// The empty answer is the same shape as "this agent has nothing stored", which is the point:
// the two are indistinguishable from the outside, and nothing about the agent leaks.
func TestAnOperatorReadsNothingOfAnAgentTheyCannotSee(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{aMemory("a secret nobody should read")})
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-hidden", InvocationID: "inv-hidden", Tool: "search_memories", Text: "the plan", OK: true})
	url := serveVisible(t, mem0Srv.client(), log)

	cases := []struct {
		name string
		tool string
		args map[string]any
		want string
	}{
		{"a search", "search_agent_memories", map[string]any{"agent": "a-hidden", "query": "the plan"}, `{"memories":[]}`},
		{"a list", "list_agent_memories", map[string]any{"agent": "a-hidden"}, `{"memories":[]}`},
		// A run of an agent the caller cannot read: the rows exist and are not shown.
		{"a run of that agent", "get_memory_activity", map[string]any{"invocation_id": "inv-hidden"}, `{"activity":[]}`},
		{"that agent's recent calls", "get_memory_activity", map[string]any{"agent": "a-hidden"}, `{"activity":[]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := textContent(t, callTool(t, url, 1, tc.tool, tc.args))
			if got != tc.want {
				t.Errorf("answer = %s, want %s", got, tc.want)
			}
		})
	}

	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none for an agent the caller may not read", n)
	}
}

// TestOperatorReadsWhatTheyMaySee is the same three reads on the other side of the check:
// mem0 is asked about the agent named in the call — not about the caller, whose own memory
// is not what an operator asked for — and the memories come back.
func TestOperatorReadsWhatTheyMaySee(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the build runs on tuesdays", UserID: "a-target", Score: ptr(0.7)},
	})
	url := serveVisible(t, mem0Srv.client(), nil)

	got := memoriesIn(t, callTool(t, url, 1, "search_agent_memories", map[string]any{
		"agent": "a-target", "query": "build day",
	}))
	if len(got.Memories) != 1 || got.Memories[0].Memory != "the build runs on tuesdays" {
		t.Fatalf("answer = %+v, want the target agent's memory", got.Memories)
	}

	call := mem0Srv.last(t)
	if call.userID() != "a-target" {
		t.Errorf("mem0 was asked about user_id %q, want the agent the call named", call.userID())
	}
	if call.body["query"] != "build day" {
		t.Errorf("query = %v, want the query the operator gave", call.body["query"])
	}
}

// TestOperatorLimitsAreBoundedLikeTheAgents: the same ceilings the agent tools carry, so one
// read cannot ask mem0 for more than an agent's own browse may.
func TestOperatorLimitsAreBoundedLikeTheAgents(t *testing.T) {
	tests := []struct {
		tool string
		args map[string]any
		// A search carries its count in the posted body and a list in the query
		// string, because that is how mem0 takes them; the ceiling has to hold on
		// whichever of the two the call used.
		param string
		want  string
	}{
		{"search_agent_memories", map[string]any{"agent": "a-target", "query": "q"}, "top_k", "5"},
		{"search_agent_memories", map[string]any{"agent": "a-target", "query": "q", "limit": 500}, "top_k", "20"},
		// The list ceiling on the same two edges: what an operator gets when they did
		// not say, and what a request for five hundred actually reaches mem0 with.
		{"list_agent_memories", map[string]any{"agent": "a-target"}, "limit", "20"},
		{"list_agent_memories", map[string]any{"agent": "a-target", "limit": 500}, "limit", "100"},
	}

	for _, tt := range tests {
		mem0Srv := newFakeMem0(t)
		url := serveVisible(t, mem0Srv.client(), nil)

		callTool(t, url, 1, tt.tool, tt.args)

		last := mem0Srv.last(t)
		got := ""
		if raw, ok := last.body[tt.param]; ok {
			got = strconv.FormatFloat(raw.(float64), 'f', -1, 64)
		} else {
			got = last.query.Get(tt.param)
		}
		if got != tt.want {
			t.Errorf("%s %s = %q, want %q", tt.tool, tt.param, got, tt.want)
		}
	}
}

// -- the activity log ------------------------------------------------------------------

// TestGetMemoryActivityReadsOneRunBack is the invocation view: the memory calls of one run,
// oldest first, with the row a failed call left behind in them.
func TestGetMemoryActivityReadsOneRunBack(t *testing.T) {
	log := openLog(t)
	base := time.Now().UTC().Truncate(time.Second)
	seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-1", Tool: "search_memories",
		Text: "build day", ResultCount: 2, OK: true, At: base})
	seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-1", Tool: "add_memory",
		Text: "the build runs on tuesdays", ResultCount: 1, OK: false, Error: "mem0 unreachable", At: base.Add(time.Second)})
	seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-2", Tool: "list_memories",
		Text: "", ResultCount: 0, OK: true, At: base.Add(2 * time.Second)})
	url := serveVisible(t, nil, log)

	answer := activityIn(t, callTool(t, url, 1, "get_memory_activity", map[string]any{"invocation_id": "inv-1"}))
	if len(answer.Activity) != 2 {
		t.Fatalf("answer = %+v, want the two calls of inv-1", answer.Activity)
	}
	if answer.Activity[0].Tool != "search_memories" || answer.Activity[1].Tool != "add_memory" {
		t.Errorf("tools = %q, %q, want the calls in the order they happened",
			answer.Activity[0].Tool, answer.Activity[1].Tool)
	}
	if !answer.Activity[0].OK || answer.Activity[0].ResultCount != 2 {
		t.Errorf("first row = %+v, want the successful call it was", answer.Activity[0])
	}
	if answer.Activity[1].OK || answer.Activity[1].Error != "mem0 unreachable" {
		t.Errorf("second row = %+v, want the failed call it was", answer.Activity[1])
	}
	for _, row := range answer.Activity {
		if row.Agent != "a-target" || row.InvocationID != "inv-1" {
			t.Errorf("row = %+v, want the run it was read from", row)
		}
		if row.At.IsZero() {
			t.Errorf("row = %+v, want the moment the call happened", row)
		}
	}
}

// TestGetMemoryActivityReadsOneAgentBack is the operator's read of one agent: recent calls,
// newest first, bounded to a page rather than the whole history.
func TestGetMemoryActivityReadsOneAgentBack(t *testing.T) {
	log := openLog(t)
	base := time.Now().UTC().Truncate(time.Second)
	for i := range 3 {
		seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-1", Tool: "search_memories",
			Text: "q", ResultCount: 1, OK: true, At: base.Add(time.Duration(i) * time.Second)})
	}
	url := serveVisible(t, nil, log)

	answer := activityIn(t, callTool(t, url, 1, "get_memory_activity", map[string]any{"agent": "a-target"}))
	if len(answer.Activity) != 3 {
		t.Fatalf("answer = %d rows, want the agent's 3 calls", len(answer.Activity))
	}
	if answer.Activity[0].At.Before(answer.Activity[1].At) {
		t.Errorf("rows = %v, want newest first", answer.Activity)
	}
}

// TestGetMemoryActivityWantsToKnowWhatToRead: neither argument is not "everything", because
// everything would be every agent the plugin has ever seen — a list this plugin has no way to
// ask the hub about without naming the candidates first.
func TestGetMemoryActivityWantsToKnowWhatToRead(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-1", Tool: "list_memories", OK: true})
	url := serveVisible(t, nil, log)

	got := toolErrorText(t, callTool(t, url, 1, "get_memory_activity", nil))
	for _, name := range []string{"agent", "invocation_id"} {
		if !strings.Contains(got, name) {
			t.Errorf("refusal = %q, want it to name the %q argument", got, name)
		}
	}
}

// TestGetMemoryActivityLeavesNoRow: the log is what this tool reads, and a call that only
// read it has no memory use of its own to record. Writing one would have the log fill with
// rows about reading the log.
func TestGetMemoryActivityLeavesNoRow(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-target", InvocationID: "inv-1", Tool: "list_memories", OK: true})
	url := serveVisible(t, nil, log)

	callTool(t, url, 1, "get_memory_activity", map[string]any{"agent": "a-target"})
	callTool(t, url, 1, "get_memory_activity", map[string]any{"invocation_id": "inv-1"})

	if entries := rows(t, log, "a-target"); len(entries) != 1 {
		t.Errorf("log holds %d rows, want only the one that was seeded: %+v", len(entries), entries)
	}
}

// TestGetMemoryActivityWithoutTheLog is a plugin with no DATA_DIR: there is nothing to read,
// and saying so beats answering as though the agent had made no calls.
func TestGetMemoryActivityWithoutTheLog(t *testing.T) {
	url := serveVisible(t, nil, nil)

	got := toolErrorText(t, callTool(t, url, 1, "get_memory_activity", map[string]any{"agent": "a-target"}))
	if !strings.Contains(got, "activity log") {
		t.Errorf("tool error = %q, want it to name the missing log", got)
	}
}

// -- what each call leaves behind --------------------------------------------------------

// TestAnOperatorCallLeavesItsRow is the other half of the log: an operator's read is a call
// too, filed under the agent whose memory was looked at — which is what lets the overview
// count a search an operator made as the search it was.
func TestAnOperatorCallLeavesItsRow(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{aMemory("one"), aMemory("two")})
	log := openLog(t)
	url := serveVisible(t, mem0Srv.client(), log)

	callTool(t, url, 1, "search_agent_memories", map[string]any{"agent": "a-target", "query": "build day"})
	callTool(t, url, 2, "list_agent_memories", map[string]any{"agent": "a-target"})

	entries := rows(t, log, "a-target")
	if len(entries) != 2 {
		t.Fatalf("log holds %d rows, want one per call: %+v", len(entries), entries)
	}
	// Newest first: the list second, the search first.
	if entries[0].Tool != "list_agent_memories" || entries[1].Tool != "search_agent_memories" {
		t.Errorf("tools = %q, %q, want the two operator reads", entries[0].Tool, entries[1].Tool)
	}
	for _, e := range entries {
		if e.Agent != "a-target" {
			t.Errorf("row = %+v, want the agent the call read", e)
		}
		// An operator's call is not a run: there is no invocation to file it under.
		if e.InvocationID != "" {
			t.Errorf("row = %+v, want no invocation on an operator's call", e)
		}
		if !e.OK || e.ResultCount != 2 {
			t.Errorf("row = %+v, want the successful call it was", e)
		}
	}
	if got := entries[1].Text; got != "build day" {
		t.Errorf("search row text = %q, want the query the operator asked", got)
	}
}

// TestAFailedOperatorReadIsAToolErrorAndAnUnsuccessfulRow is review focus 1 on the operator's
// side: the console has to be able to say mem0 was unreachable when an operator looked.
func TestAFailedOperatorReadIsAToolErrorAndAnUnsuccessfulRow(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusServiceUnavailable, nil)
	log := openLog(t)
	url := serveVisible(t, mem0Srv.client(), log)

	got := toolErrorText(t, callTool(t, url, 1, "list_agent_memories", map[string]any{"agent": "a-target"}))
	if got != "mem0 returned 503" {
		t.Errorf("tool error = %q, want the status mem0 answered with", got)
	}

	entries := rows(t, log, "a-target")
	if len(entries) != 1 {
		t.Fatalf("log holds %d rows, want the failed call: %+v", len(entries), entries)
	}
	if e := entries[0]; e.OK || e.Error != "mem0 returned 503" || e.Tool != "list_agent_memories" {
		t.Errorf("row = %+v, want the failed read it was", e)
	}
}

// TestAnOperatorToolWithoutMem0 says what is missing rather than that the agent has nothing
// stored — the agent tools' rule, applied to the operator's.
func TestAnOperatorToolWithoutMem0(t *testing.T) {
	log := openLog(t)
	url := serveVisible(t, nil, log)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"search_agent_memories", map[string]any{"agent": "a-target", "query": "q"}},
		{"list_agent_memories", map[string]any{"agent": "a-target"}},
	} {
		got := toolErrorText(t, callTool(t, url, 1, tc.tool, tc.args))
		if got != "mem0 is not configured" {
			t.Errorf("%s: tool error = %q, want the missing configuration named", tc.tool, got)
		}
	}

	entries := rows(t, log, "a-target")
	if len(entries) != 2 {
		t.Fatalf("log holds %d rows, want one per call: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if e.OK || e.Error != "mem0 is not configured" {
			t.Errorf("row = %+v, want a failed call", e)
		}
	}
}

// -- the arguments ----------------------------------------------------------------------

// TestOperatorToolsRefuseAMissingArgument, and the row question goes with it: with no agent
// named there is no agent to file the call under, which is the agent tools' rule too.
func TestOperatorToolsRefuseAMissingArgument(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveVisible(t, mem0Srv.client(), log)

	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"search_agent_memories", map[string]any{"query": "q"}, "agent"},
		{"search_agent_memories", map[string]any{"agent": "a-target"}, "query"},
		{"list_agent_memories", nil, "agent"},
	}

	for _, tc := range cases {
		t.Run(tc.tool+" without "+tc.want, func(t *testing.T) {
			got := toolErrorText(t, callTool(t, url, 1, tc.tool, tc.args))
			if !strings.Contains(got, tc.want) {
				t.Errorf("refusal = %q, want it to name the %q argument", got, tc.want)
			}
		})
	}

	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none for calls with nothing to read", n)
	}
	// Only the call that named an agent has an agent to file its row under. The two that
	// named none are the agent tools' rule: a call with no agent behind it is not evidence
	// of anything, so it leaves nothing behind.
	entries := rows(t, log, "a-target")
	if len(entries) != 1 {
		t.Fatalf("log holds %d rows, want the one call that named its agent: %+v", len(entries), entries)
	}
	if e := entries[0]; e.OK || e.Tool != "search_agent_memories" || !strings.Contains(e.Error, "query") {
		t.Errorf("row = %+v, want the failed search that named its agent", e)
	}
}

// -- who may call, and who the check is asked of -----------------------------------------

// TestOperatorToolsRefuseACallerThatIsNotAnOperator is the agent tools' rule turned round: the
// operator's reads answer a person and nobody else. Both halves of the boundary get their turn:
// an agent is never listed the operator's tools, and the transport refuses a call to a tool a
// caller was not listed; the hub's own caller IS listed every tool so that listing works, so
// for that caller the handler is where the call stops.
func TestOperatorToolsRefuseACallerThatIsNotAnOperator(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	args := map[string]any{"agent": "a-target", "query": "q", "invocation_id": "inv-1"}

	// An agent: the tools are out of its list, so the call never reaches a handler.
	agentURL := serveOperator(t, agentResolver(), mem0Srv.client(), log, visibility.AllowList{Agents: []string{"a-target"}})
	for _, tool := range operatorToolsWant {
		msg := rpcWith(t, nil, agentURL, 3, "tools/call", map[string]any{"name": tool, "arguments": args})
		switch {
		case msg.Error != nil:
			t.Logf("%s: refused as a jsonrpc error: %d %s", tool, msg.Error.Code, msg.Error.Message)
		case len(msg.Result) > 0 && strings.Contains(string(msg.Result), `"isError":true`):
			t.Logf("%s: refused as a tool error: %s", tool, toolErrorText(t, msg.Result))
		default:
			t.Errorf("%s: an agent's tools/call succeeded: %s", tool, msg.Result)
		}
	}

	// The hub's caller: listed every tool, and refused by the handler rather than by the list.
	pluginURL := serveOperator(t, pluginResolver(), mem0Srv.client(), log, visibility.AllowList{Agents: []string{"a-target"}})
	for _, tool := range operatorToolsWant {
		got := toolErrorText(t, callTool(t, pluginURL, 1, tool, args))
		if got != "tool not available for this caller" {
			t.Errorf("%s: tool error = %q, want the refusal naming the caller's kind", tool, got)
		}
	}

	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests from callers with no operator audience, want none", n)
	}
	if entries := rows(t, log, "a-target"); len(entries) != 0 {
		t.Errorf("log holds %d rows for calls that were never an operator's: %+v", len(entries), entries)
	}
}

// TestOperatorToolsRefuseACallerNobodyResolved: nothing was resolved, so nothing about
// anybody's agents gets answered.
func TestOperatorToolsRefuseACallerNobodyResolved(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	url := serveOperator(t, fakeResolver{}, mem0Srv.client(), nil,
		visibility.AllowList{Agents: []string{"a-target"}})

	for _, tool := range []string{"search_agent_memories", "list_agent_memories", "get_memory_activity"} {
		if got := toolErrorText(t, callTool(t, url, 1, tool, map[string]any{"agent": "a-target"})); got != "missing caller" {
			t.Errorf("%s: tool error = %q, want the refusal naming the missing caller", tool, got)
		}
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none", n)
	}
}

// TestTheVisibilityCheckGoesOutWithTheCallersOwnCredential runs the whole path over the wire:
// an operator's tools/call carries only a credential, and the lookup that decides what they
// may read has to go to the hub with that bearer and not with the plugin's. Asked as itself,
// the plugin sees every agent — which is the bug, wearing a different hat.
func TestTheVisibilityCheckGoesOutWithTheCallersOwnCredential(t *testing.T) {
	var bearers []string
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/plugin-context":
			// The caller answer, for the resolver: this is an operator.
			bearers = append(bearers, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(hub.Caller{PluginID: "memory", Kind: "user", Sub: "user:operator"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/plugin-context/visible":
			bearers = append(bearers, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			var req struct {
				Names []string `json:"names"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string][]string{"visible": req.Names})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hubSrv.Close)

	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{aMemory("one")})
	vis := visibility.NewChecker(hub.NewClient(hubSrv.URL))
	url := serveOperator(t, caller.New(hub.NewClient(hubSrv.URL)), mem0Srv.client(), nil, vis)

	header := http.Header{}
	header.Set("X-Ainsel-Credential", "tok-operator")
	got := memoriesIn(t, callWith(t, header, url, 1, "tools/call", map[string]any{
		"name":      "list_agent_memories",
		"arguments": map[string]any{"agent": "a-target"},
	}).Result)
	if len(got.Memories) != 1 {
		t.Fatalf("answer = %+v, want the memory behind the agent the operator may read", got.Memories)
	}

	// The identity behind the answer is the caller's, all the way to the hub: the caller
	// lookup and the visibility lookup, each asked with the bearer that arrived.
	if len(bearers) == 0 {
		t.Fatal("the hub was asked nothing")
	}
	for _, b := range bearers {
		if b != "tok-operator" {
			t.Fatalf("the hub was asked with %q, want the caller's own credential", b)
		}
	}
}

// TestAFailedVisibilityCheckIsNotAnEmptyResult: "you may not see this" is an empty answer and
// "nobody could be asked" is an error. Flattening the second into the first would have a hub
// outage read as an agent with nothing stored.
func TestAFailedVisibilityCheckIsNotAnEmptyResult(t *testing.T) {
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(hubSrv.Close)

	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	vis := visibility.NewChecker(hub.NewClient(hubSrv.URL))
	url := serveOperator(t, userResolver(), mem0Srv.client(), log, vis)

	// The activity tool asks the same question twice — once about an agent it was named,
	// once about the agents a run's rows turn out to name — and both answers come from
	// the hub. A hub that cannot be asked has not said these rows are invisible; it said
	// nothing, which is the case that must arrive as an error.
	seed(t, log, activity.Entry{Agent: "a-seed", InvocationID: "inv-seeded", Tool: "search_memories",
		Text: "seeded", ResultCount: 1, OK: true, At: time.Now().UTC()})

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"search_agent_memories", map[string]any{"agent": "a-target", "query": "q"}},
		{"list_agent_memories", map[string]any{"agent": "a-target"}},
		{"get_memory_activity", map[string]any{"agent": "a-target"}},
		{"get_memory_activity", map[string]any{"invocation_id": "inv-seeded"}},
	} {
		got := toolErrorText(t, callTool(t, url, 1, tc.tool, tc.args))
		if !strings.Contains(got, "visibility") {
			t.Errorf("%s: tool error = %q, want the failed check named", tc.tool, got)
		}
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none when the check failed", n)
	}

	entries := rows(t, log, "a-target")
	if len(entries) != 2 {
		t.Fatalf("log holds %d rows, want the two failed calls: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if e.OK {
			t.Errorf("row = %+v, want a failed call", e)
		}
	}
}

// TestOperatorToolsWithoutAChecker refuse rather than guess: a plugin with no hub has nobody
// to ask what a caller may see, and "everything" is the wrong answer to give an operator. Each
// call is given the arguments it needs to reach that question — a call missing one of them is
// refused for the argument before it is refused for the checker it never got to ask.
func TestOperatorToolsWithoutAChecker(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveOperator(t, userResolver(), mem0Srv.client(), log, nil)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"search_agent_memories", map[string]any{"agent": "a-target", "query": "q"}},
		{"list_agent_memories", map[string]any{"agent": "a-target"}},
		{"get_memory_activity", map[string]any{"agent": "a-target"}},
	} {
		got := toolErrorText(t, callTool(t, url, 1, tc.tool, tc.args))
		if !strings.Contains(got, "visibility") {
			t.Errorf("%s: tool error = %q, want the missing checker named", tc.tool, got)
		}
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests with no checker to ask, want none", n)
	}
}

// -- the schemas ------------------------------------------------------------------------

// TestOperatorToolsAskByAgentAndNotByUser: the argument that names whose memory is read is
// called agent and takes the agent's resource id. It is the operator's only say over the
// scope, and it is checked against the hub's answer before anything is read.
func TestOperatorToolsAskByAgentAndNotByUser(t *testing.T) {
	url := serveVisible(t, nil, nil)

	var listed struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
		} `json:"tools"`
	}
	callResult(t, url, 2, "tools/list", map[string]any{}, &listed)

	found := map[string]any{}
	for _, tool := range listed.Tools {
		found[tool.Name] = tool.InputSchema["properties"]
	}
	for _, name := range operatorReadToolsWant {
		props, ok := found[name]
		if !ok {
			t.Fatalf("%s is not listed to an operator: %v", name, listed.Tools)
		}
		object, _ := props.(map[string]any)
		if _, ok := object["agent"]; !ok {
			t.Errorf("%s declares no %q argument: %v", name, "agent", props)
		}
		for _, forbidden := range []string{"user_id", "agent_id"} {
			if _, ok := object[forbidden]; ok {
				t.Errorf("%s declares %q, which is not the name this plugin asks an agent by", name, forbidden)
			}
		}
	}
}

// TestOperatorToolsAreReadOnly states the annotations the manifest's audience already implies:
// nothing an operator is offered here writes or forgets a memory.
func TestOperatorToolsAreReadOnly(t *testing.T) {
	url := serveVisible(t, nil, nil)

	var listed struct {
		Tools []struct {
			Name        string         `json:"name"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	callResult(t, url, 2, "tools/list", map[string]any{}, &listed)

	for _, tool := range listed.Tools {
		if !slices.Contains([]string{"search_agent_memories", "list_agent_memories", "get_memory_activity"}, tool.Name) {
			continue
		}
		if tool.Annotations["readOnlyHint"] != true {
			t.Errorf("%s: readOnlyHint = %v, want true", tool.Name, tool.Annotations["readOnlyHint"])
		}
		if tool.Annotations["destructiveHint"] != false {
			t.Errorf("%s: destructiveHint = %v, want false", tool.Name, tool.Annotations["destructiveHint"])
		}
	}
}
