package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/caller"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	_ "modernc.org/sqlite"
)

// -- the test doubles ---------------------------------------------------------------

// fakeResolver is a caller.Resolver that answers with one caller, so a test of the tools
// says who is calling without running a hub — which is the reason Resolve is an interface
// at all.
type fakeResolver struct {
	caller hub.Caller
	ok     bool
}

func (f fakeResolver) Resolve(context.Context, *http.Request) (hub.Caller, bool) {
	return f.caller, f.ok
}

// agentResolver answers with the calling agent, in the run the activity row has to be
// filed under.
func agentResolver() fakeResolver {
	return fakeResolver{caller: hub.Caller{
		PluginID:     "memory",
		Kind:         "agent",
		Sub:          "agent:a-refiner",
		InvocationID: "inv-1",
	}, ok: true}
}

// mem0Call is one request the tools made to mem0: everything a test asks about it.
type mem0Call struct {
	method string
	path   string
	query  url.Values
	body   map[string]any
	// raw is the body as it went out, for the checks that care about the whole of it —
	// that a hostile argument did not ride along, that a long content arrived entire.
	raw string
}

// userID is the user_id the call asked about, wherever it was put: in the body of a POST,
// in the query of a GET.
func (c mem0Call) userID() string {
	if v, ok := c.body["user_id"].(string); ok {
		return v
	}
	return c.query.Get("user_id")
}

// fakeMem0 is a mem0 server for a test to point the tools at: it keeps every request it
// was sent and answers with whatever the test told it to. It answers the {"results": [...]}
// envelope a real self-hosted mem0 answers a list with, so the tools are read through the
// shape they meet in the cluster.
type fakeMem0 struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []mem0Call

	status   int
	memories []mem0.Memory
}

// newFakeMem0 starts the server and answers 200 with nothing until told otherwise.
func newFakeMem0(t *testing.T) *fakeMem0 {
	f := &fakeMem0{status: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := mem0Call{method: r.Method, path: r.URL.Path, query: r.URL.Query(), raw: string(raw)}
		if len(strings.TrimSpace(call.raw)) > 0 {
			// A body that is not a JSON object is worth seeing rather than hiding: the
			// test that reads it back gets nil and can check raw itself.
			_ = json.Unmarshal(raw, &call.body)
		}

		f.mu.Lock()
		f.calls = append(f.calls, call)
		status, memories := f.status, f.memories
		f.mu.Unlock()

		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": memories})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// answer says how mem0 replies from here on.
func (f *fakeMem0) answer(status int, memories []mem0.Memory) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.memories = status, memories
}

// client is the mem0 client for this server — the one a plugin run with MEM0_URL pointed
// at it would build.
func (f *fakeMem0) client() *mem0.Client {
	return mem0.New(f.srv.URL, "", nil)
}

// requests returns the requests the tools made, oldest first.
func (f *fakeMem0) requests() []mem0Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mem0Call(nil), f.calls...)
}

// last is the most recent request, and the test's complaint if there was not exactly one.
func (f *fakeMem0) last(t *testing.T) mem0Call {
	t.Helper()

	calls := f.requests()
	if len(calls) != 1 {
		t.Fatalf("mem0 got %d requests, want exactly 1", len(calls))
	}
	return calls[0]
}

// openLog opens the activity log in a directory of the test's own.
func openLog(t *testing.T) *activity.Store {
	t.Helper()

	log, err := activity.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open activity log: %v", err)
	}
	t.Cleanup(func() {
		if err := log.Close(); err != nil {
			t.Errorf("close activity log: %v", err)
		}
	})
	return log
}

// rows reads the log back by agent, newest first, and fails the test over a log that
// cannot be read: every test here is about what landed in it.
func rows(t *testing.T, log *activity.Store, agent string) []activity.Entry {
	t.Helper()

	entries, err := log.ByAgent(context.Background(), agent, 0)
	if err != nil {
		t.Fatalf("read the log for %q: %v", agent, err)
	}
	return entries
}

// serveTools puts the endpoint behind real HTTP and returns its URL. Whatever a test does
// not pass in is nil — no resolver, no mem0, no activity log, no hub to ask what a caller may
// see — which is the shape of a plugin that has none of them configured. The agent tools need
// none of the last: an agent's own memory is not a visibility question.
func serveTools(t *testing.T, res caller.Resolver, mem *mem0.Client, log *activity.Store) string {
	t.Helper()

	srv := httptest.NewServer(NewHandler("0.1.0", res, mem, log, nil, nil, nil, nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

// serveAgent puts the endpoint in front of the agent caller and returns its URL.
func serveAgent(t *testing.T, mem *mem0.Client, log *activity.Store) string {
	t.Helper()
	return serveTools(t, agentResolver(), mem, log)
}

// callTool makes a tools/call and returns the result, failing the test over a JSON-RPC
// error: a tool refusing is a result with isError, not a transport failure.
func callTool(t *testing.T, url string, id int, tool string, args map[string]any) json.RawMessage {
	t.Helper()

	if args == nil {
		args = map[string]any{}
	}
	msg := callWith(t, nil, url, id, "tools/call", map[string]any{"name": tool, "arguments": args})
	return msg.Result
}

// toolErrorText pulls the text out of a tools/call result that has to be an error.
func toolErrorText(t *testing.T, raw json.RawMessage) string {
	t.Helper()

	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode tool result: %v", err)
	}
	if !result.IsError {
		t.Fatalf("tool answered successfully, want an error: %s", raw)
	}
	if len(result.Content) != 1 || result.Content[0].Type != "text" {
		t.Fatalf("tool error content = %s, want one text item", raw)
	}
	return result.Content[0].Text
}

// storedMemories is what a successful tool answers with: the memories it found, in the
// JSON the calling agent reads.
type storedMemories struct {
	Memories []mem0.Memory `json:"memories"`
}

// memoriesIn decodes a successful tool result, failing the test over an error result.
func memoriesIn(t *testing.T, raw json.RawMessage) storedMemories {
	t.Helper()

	var result storedMemories
	if err := json.Unmarshal([]byte(textContent(t, raw)), &result); err != nil {
		t.Fatalf("decode tool answer: %v", err)
	}
	return result
}

// aMemory is one memory a fake mem0 has to give back.
func aMemory(text string) mem0.Memory {
	return mem0.Memory{ID: "m-1", Memory: text, UserID: "a-refiner"}
}

// -- scoping ------------------------------------------------------------------------

// TestAgentToolsAreScopedToTheCaller is review focus 2: an agent that names another agent
// gets its own memory anyway. The name of the agent a call is about is never an argument,
// so the ones a caller can think of to pass are dropped on the floor — and never reach
// mem0, in any position.
func TestAgentToolsAreScopedToTheCaller(t *testing.T) {
	tests := []struct {
		tool string
		args map[string]any
	}{
		{"add_memory", map[string]any{"content": "the build runs on tuesdays", "user_id": "a-victim", "agent": "a-victim"}},
		{"search_memories", map[string]any{"query": "which day is the build", "user_id": "a-victim", "agent": "a-victim"}},
		{"list_memories", map[string]any{"user_id": "a-victim", "agent": "a-victim", "agent_id": "a-victim"}},
	}

	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			mem0Srv := newFakeMem0(t)
			url := serveAgent(t, mem0Srv.client(), nil)

			memoriesIn(t, callTool(t, url, 1, tt.tool, tt.args))

			call := mem0Srv.last(t)
			if got := call.userID(); got != "a-refiner" {
				t.Errorf("mem0 was asked about user_id %q, want the caller's own %q", got, "a-refiner")
			}
			// Not in the body, not in the query, not renamed into another field: nowhere.
			for _, where := range []string{call.raw, call.query.Encode()} {
				if strings.Contains(where, "a-victim") {
					t.Errorf("the other agent's id reached mem0 after all: %s", where)
				}
			}
		})
	}
}

// -- the arguments, and what mem0 is asked for ---------------------------------------

// TestSearchMemoriesAsksForTheQueryAndAPage pins the search call: the query whole, the
// caller's id, and a top_k that is the default when none was asked for and the ceiling
// when more was.
func TestSearchMemoriesAsksForTheQueryAndAPage(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		want any
	}{
		{"the default page", map[string]any{"query": "build day"}, float64(5)},
		{"a asked-for page", map[string]any{"query": "build day", "limit": 3}, float64(3)},
		{"more than the ceiling", map[string]any{"query": "build day", "limit": 500}, float64(20)},
		{"not a page at all", map[string]any{"query": "build day", "limit": 0}, float64(5)},
		{"a negative page", map[string]any{"query": "build day", "limit": -4}, float64(5)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem0Srv := newFakeMem0(t)
			url := serveAgent(t, mem0Srv.client(), nil)

			callTool(t, url, 1, "search_memories", tt.args)

			call := mem0Srv.last(t)
			if call.method != http.MethodPost || call.path != "/search" {
				t.Errorf("mem0 call = %s %s, want POST /search", call.method, call.path)
			}
			if got := call.body["query"]; got != "build day" {
				t.Errorf("query = %v, want the query the caller gave", got)
			}
			// JSON numbers arrive as float64, which is what a mem0 reading the same body
			// would see.
			if got := call.body["top_k"]; got != tt.want {
				t.Errorf("top_k = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestListMemoriesAsksForAPage is the same for the browse: GET /memories with the caller's
// id and a bounded limit.
func TestListMemoriesAsksForAPage(t *testing.T) {
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{"the default page", nil, "20"},
		{"a asked-for page", map[string]any{"limit": 7}, "7"},
		{"more than the ceiling", map[string]any{"limit": 5000}, "100"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mem0Srv := newFakeMem0(t)
			url := serveAgent(t, mem0Srv.client(), nil)

			callTool(t, url, 1, "list_memories", tt.args)

			call := mem0Srv.last(t)
			if call.method != http.MethodGet || call.path != "/memories" {
				t.Errorf("mem0 call = %s %s, want GET /memories", call.method, call.path)
			}
			if got := call.query.Get("limit"); got != tt.want {
				t.Errorf("limit = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAddMemorySendsTheContentAndTheCallerTags pins the store: one message, the content
// whole (it is mem0's job to decide what is worth remembering out of it, and that needs
// all of it), and the metadata the caller tagged it with.
func TestAddMemorySendsTheContentAndTheCallerTags(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	url := serveAgent(t, mem0Srv.client(), nil)

	content := strings.Repeat("a very long note. ", 5000) // ~90 KB, over what the log keeps
	memoriesIn(t, callTool(t, url, 1, "add_memory", map[string]any{
		"content":  content,
		"metadata": map[string]any{"project": "aic"},
	}))

	call := mem0Srv.last(t)
	if call.method != http.MethodPost || call.path != "/memories" {
		t.Errorf("mem0 call = %s %s, want POST /memories", call.method, call.path)
	}
	messages, ok := call.body["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %v, want one message", call.body["messages"])
	}
	message, ok := messages[0].(map[string]any)
	if !ok {
		t.Fatalf("message = %v, want an object", messages[0])
	}
	if got := message["content"]; got != content {
		t.Errorf("mem0 got %d characters of content, want all %d", len(got.(string)), len(content))
	}
	if got := message["role"]; got != "user" {
		t.Errorf("role = %v, want %q", got, "user")
	}
	metadata, ok := call.body["metadata"].(map[string]any)
	if !ok || metadata["project"] != "aic" {
		t.Errorf("metadata = %v, want the tags the caller gave", call.body["metadata"])
	}
}

// TestAddMemoryWithoutContentIsRefused is the one required argument of the one tool that
// writes. It is refused rather than answered with an empty memory.
func TestAddMemoryWithoutContentIsRefused(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	for _, args := range []map[string]any{nil, {"content": "   "}} {
		got := toolErrorText(t, callTool(t, url, 1, "add_memory", args))
		if !strings.Contains(got, "content") {
			t.Errorf("refusal = %q, want one naming the argument it is missing", got)
		}
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none for a call with nothing to store", n)
	}

	// And a call that never reached mem0 is still a call the agent made.
	entries := rows(t, log, "a-refiner")
	if len(entries) != 2 {
		t.Fatalf("log holds %d rows, want one per refused call", len(entries))
	}
	for _, e := range entries {
		if e.OK || e.Tool != "add_memory" || !strings.Contains(e.Error, "content") {
			t.Errorf("row = %+v, want a failed add_memory call naming the missing argument", e)
		}
	}
}

// -- the answer ---------------------------------------------------------------------

// TestAgentToolsAnswerWithTheCallerMemories is the round trip: what mem0 returns comes back
// to the agent, scores and all, and an empty list is an empty list rather than an error.
func TestAgentToolsAnswerWithTheCallerMemories(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the build runs on tuesdays", UserID: "a-refiner", Score: ptr(0.82)},
		{ID: "m-2", Memory: "the release notes go in the changelog", UserID: "a-refiner", Score: ptr(0.41)},
	})
	url := serveAgent(t, mem0Srv.client(), nil)

	got := memoriesIn(t, callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"}))
	if len(got.Memories) != 2 {
		t.Fatalf("answer = %+v, want both memories", got.Memories)
	}
	if got.Memories[0].Memory != "the build runs on tuesdays" || got.Memories[0].Score == nil || *got.Memories[0].Score != 0.82 {
		t.Errorf("first memory = %+v, want the memory and its score", got.Memories[0])
	}
}

// -- the log ------------------------------------------------------------------------

// TestEachAgentToolCallWritesOneActivityRow is the log's whole point, one row per call:
// which agent, which run, which tool, what it was asked, and how much came back.
func TestEachAgentToolCallWritesOneActivityRow(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{aMemory("one"), aMemory("two")})
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	callTool(t, url, 1, "add_memory", map[string]any{"content": "the build runs on tuesdays"})
	callTool(t, url, 2, "search_memories", map[string]any{"query": "build day"})
	callTool(t, url, 3, "list_memories", nil)

	// Newest first, which is the order the log answers an agent's calls in.
	entries := rows(t, log, "a-refiner")
	if len(entries) != 3 {
		t.Fatalf("log holds %d rows, want 3: %+v", len(entries), entries)
	}
	wantTools := []string{"list_memories", "search_memories", "add_memory"}
	wantText := []string{"", "build day", "the build runs on tuesdays"}
	for i, e := range entries {
		if e.Tool != wantTools[i] {
			t.Errorf("row %d tool = %q, want %q", i, e.Tool, wantTools[i])
		}
		if e.Text != wantText[i] {
			t.Errorf("row %d text = %q, want %q", i, e.Text, wantText[i])
		}
		if e.Agent != "a-refiner" {
			t.Errorf("row %d agent = %q, want the caller's own id", i, e.Agent)
		}
		if e.InvocationID != "inv-1" {
			t.Errorf("row %d invocation = %q, want the run the caller belongs to", i, e.InvocationID)
		}
		if !e.OK {
			t.Errorf("row %d = %+v, want a successful call", i, e)
		}
		if e.Error != "" {
			t.Errorf("row %d error = %q, want none on a successful call", i, e.Error)
		}
		if e.ResultCount != 2 {
			t.Errorf("row %d result_count = %d, want the 2 memories mem0 answered with", i, e.ResultCount)
		}
		if e.At.IsZero() {
			t.Errorf("row %d has no time on it", i)
		}
	}
}

// TestAFailedCallIsAToolErrorAndAnUnsuccessfulRow is review focus 1: mem0 answering 500
// gives the agent a tool error and the log a row that says the call did not work — because
// "mem0 was down for this run" is the answer the console has to be able to give.
func TestAFailedCallIsAToolErrorAndAnUnsuccessfulRow(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusInternalServerError, nil)
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	got := toolErrorText(t, callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"}))
	if got != "mem0 returned 500" {
		t.Errorf("tool error = %q, want the status mem0 answered with", got)
	}

	entries := rows(t, log, "a-refiner")
	if len(entries) != 1 {
		t.Fatalf("log holds %d rows, want exactly 1: %+v", len(entries), entries)
	}
	e := entries[0]
	if e.OK {
		t.Errorf("row = %+v, want ok = false", e)
	}
	if e.Error != "mem0 returned 500" {
		t.Errorf("row error = %q, want the same failure the caller was told", e.Error)
	}
	if e.ResultCount != 0 {
		t.Errorf("row result_count = %d, want none", e.ResultCount)
	}
	if e.Tool != "search_memories" || e.Agent != "a-refiner" || e.InvocationID != "inv-1" {
		t.Errorf("row = %+v, want the call it came from", e)
	}
}

// TestARowIsWrittenAfterTheCallerHasGone is the promise the row makes to the log rather
// than to the caller: a call whose request context is already gone still gets its row,
// because the console reads this log to find out what happened in a run — including the
// calls nobody was left waiting for.
func TestARowIsWrittenAfterTheCallerHasGone(t *testing.T) {
	log := openLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	tools := memoryTools{log: log}
	tools.record(ctx, agentScope{agent: "a-refiner", invocation: "inv-1"},
		"search_memories", "build day", 0, "mem0 unreachable")

	entries := rows(t, log, "a-refiner")
	if len(entries) != 1 {
		t.Fatalf("log holds %d rows, want the row a call with a dead context still leaves: %+v", len(entries), entries)
	}
	if e := entries[0]; e.InvocationID != "inv-1" || e.OK || e.Error != "mem0 unreachable" {
		t.Errorf("row = %+v, want the failed search it came from", e)
	}
}

// TestEachCallFilesItsOwnRunInTheRow is the stale-run hazard, read back out of the log. One
// credential belongs to one run, but the answer about it is remembered for the next calls —
// and a remembered answer carries the run it was read for. Filed under that id, a call shows
// up in a run it never belonged to, in the one view the console builds from this log. So a
// row's invocation is the id the request in front of it carried, or nothing at all.
func TestEachCallFilesItsOwnRunInTheRow(t *testing.T) {
	var asked int32
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&asked, 1)
		w.Header().Set("Content-Type", "application/json")
		// The answer names the run the credential was minted for, which is the id a
		// remembered answer would otherwise hand to the next run.
		_ = json.NewEncoder(w).Encode(hub.Caller{Kind: "agent", Sub: "agent:a-refiner", InvocationID: "inv-1"})
	}))
	t.Cleanup(hubSrv.Close)

	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveTools(t, caller.New(hub.NewClient(hubSrv.URL)), mem0Srv.client(), log)

	// Three calls on one credential: two runs named, and one whose runtime sent no id.
	for _, id := range []string{"inv-1", "inv-2", ""} {
		header := http.Header{}
		header.Set("X-Ainsel-Credential", "cred-shared")
		if id != "" {
			header.Set("X-Ainsel-Invocation-Id", id)
		}
		callWith(t, header, url, 1, "tools/call", map[string]any{
			"name":      "search_memories",
			"arguments": map[string]any{"query": "build day"},
		})
	}

	// One hub answer for three calls: the second and third are the cached one, which is
	// the whole point of the case — a fresh answer really does belong to its own run.
	if n := atomic.LoadInt32(&asked); n != 1 {
		t.Fatalf("the hub was asked %d times, want the one cached answer reused", n)
	}

	entries := rows(t, log, "a-refiner")
	if len(entries) != 3 {
		t.Fatalf("log holds %d rows, want 3: %+v", len(entries), entries)
	}
	filed := map[string]int{}
	for _, e := range entries {
		filed[e.InvocationID]++
	}
	if filed["inv-1"] != 1 || filed["inv-2"] != 1 || filed[""] != 1 {
		t.Errorf("rows are filed under %v, want one per run of its own: the call that carried no id has none to invent",
			filed)
	}
}

// TestTheRowNamesTheRunTheRequestCarried pins where the invocation comes from when the
// caller's own answer does not name one: the header the hub wrote for this call.
func TestTheRowNamesTheRunTheRequestCarried(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	res := fakeResolver{caller: hub.Caller{Kind: "agent", Sub: "agent:a-refiner"}, ok: true}
	url := serveTools(t, res, mem0Srv.client(), log)

	header := http.Header{}
	header.Set("X-Ainsel-Invocation-Id", "inv-from-header")
	callWith(t, header, url, 1, "tools/call", map[string]any{
		"name":      "search_memories",
		"arguments": map[string]any{"query": "build day"},
	})

	entries := rows(t, log, "a-refiner")
	if len(entries) != 1 {
		t.Fatalf("log holds %d rows, want 1: %+v", len(entries), entries)
	}
	if got := entries[0].InvocationID; got != "inv-from-header" {
		t.Errorf("invocation = %q, want the id this request carried", got)
	}
}

// TestACallWithNoCallerLeavesNoRow: the row is filed under an agent, and a call nobody
// identified has no agent to file it under. The refusal is the answer, and nothing more.
func TestACallWithNoCallerLeavesNoRow(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	log := openLog(t)
	url := serveTools(t, fakeResolver{}, mem0Srv.client(), log)

	if got := toolErrorText(t, callTool(t, url, 1, "list_memories", nil)); got != "missing caller" {
		t.Errorf("tool error = %q, want the refusal naming the missing caller", got)
	}
	if n := len(mem0Srv.requests()); n != 0 {
		t.Errorf("mem0 got %d requests, want none", n)
	}
	if entries := rows(t, log, "a-refiner"); len(entries) != 0 {
		t.Errorf("log holds %d rows for a call with no caller: %+v", len(entries), entries)
	}
}

// The subject must be an id the plugin recognises, not merely a string to trim. A hub
// answer with kind "agent" and a subject that is not "agent:<id>" is the hub's contract
// having drifted, and trimming whatever was there would scope the call to a memory the
// caller never had — a wrong answer where a refusal was available.
func TestAnAgentCallerWithNoUsableSubjectIsRefused(t *testing.T) {
	for _, sub := range []string{"a-naked", "agent:", ""} {
		t.Run("sub="+sub, func(t *testing.T) {
			mem0Srv := newFakeMem0(t)
			log := openLog(t)
			res := fakeResolver{caller: hub.Caller{Kind: "agent", Sub: sub, InvocationID: "inv-1"}, ok: true}
			url := serveTools(t, res, mem0Srv.client(), log)

			if got := toolErrorText(t, callTool(t, url, 1, "search_memories", map[string]any{"query": "x"})); got != "caller has no agent id" {
				t.Errorf("tool error = %q, want the refusal naming the missing id", got)
			}
			if n := len(mem0Srv.requests()); n != 0 {
				t.Errorf("mem0 got %d requests, want none", n)
			}
		})
	}
}

// TestAgentToolsWithoutMem0 is the shape of a plugin with no MEM0_URL: the tools are listed
// and refused when called, rather than answering that the agent has nothing stored — which
// would be a lie about the agent's memory, not about the plugin's configuration.
func TestAgentToolsWithoutMem0(t *testing.T) {
	log := openLog(t)
	url := serveAgent(t, nil, log)

	for _, tool := range []string{"add_memory", "search_memories", "list_memories"} {
		args := map[string]any{"content": "a fact", "query": "a question"}
		got := toolErrorText(t, callTool(t, url, 1, tool, args))
		if got != "mem0 is not configured" {
			t.Errorf("%s: tool error = %q, want the missing configuration named", tool, got)
		}
	}

	entries := rows(t, log, "a-refiner")
	if len(entries) != 3 {
		t.Fatalf("log holds %d rows, want one per call: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if e.OK || e.Error != "mem0 is not configured" || e.ResultCount != 0 {
			t.Errorf("row = %+v, want a failed call with nothing counted", e)
		}
	}
}

// recallCounts reads how often an agent has recalled each memory back out of the log, and
// fails the test over a log that cannot be read: every recall test here is about what the
// search left in it.
func recallCounts(t *testing.T, log *activity.Store, agent string, memoryIDs ...string) map[string]int {
	t.Helper()

	stats, err := log.RecallStats(context.Background(), agent, memoryIDs)
	if err != nil {
		t.Fatalf("read recall stats for %q: %v", agent, err)
	}
	counts := make(map[string]int, len(stats))
	for id, s := range stats {
		counts[id] = s.Count
	}
	return counts
}

// TestSearchRecordsARecallPerReturnedMemory is the recall the dreamer reads: a search that
// hands back two memories leaves one recall for each, under the agent that searched.
func TestSearchRecordsARecallPerReturnedMemory(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the build runs on tuesdays", UserID: "a-refiner"},
		{ID: "m-2", Memory: "the release notes go in the changelog", UserID: "a-refiner"},
	})
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"})

	got := recallCounts(t, log, "a-refiner", "m-1", "m-2")
	if got["m-1"] != 1 || got["m-2"] != 1 {
		t.Errorf("recall counts = %v, want one recall each for the two memories returned", got)
	}

	// The counts do not say which run asked or where each memory sat in the answer, so the
	// run's own recalls are read back: the invocation the request carried (inv-1, from
	// agentResolver), the agent, and the rank of each memory in mem0's order.
	recalls, err := log.RecallsByInvocation(context.Background(), "inv-1")
	if err != nil {
		t.Fatalf("read recalls of inv-1: %v", err)
	}
	if len(recalls) != 2 {
		t.Fatalf("recalls of inv-1 = %+v, want one per returned memory", recalls)
	}
	// Each recall hangs on the search's own activity row, the (activity_id, memory_id, rank)
	// the spec defines, so the row is read back and its id compared.
	entries, err := log.ByInvocation(context.Background(), "inv-1")
	if err != nil {
		t.Fatalf("read the activity of inv-1: %v", err)
	}
	if len(entries) != 1 || entries[0].Tool != "search_memories" || entries[0].ID == 0 {
		t.Fatalf("activity of inv-1 = %+v, want the one search row", entries)
	}
	for i, r := range recalls {
		if r.ActivityID != entries[0].ID {
			t.Errorf("recall %d ActivityID = %d, want the search row %d", i, r.ActivityID, entries[0].ID)
		}
	}
	for i, want := range []activity.Recall{
		{Agent: "a-refiner", MemoryID: "m-1", InvocationID: "inv-1", Rank: 0},
		{Agent: "a-refiner", MemoryID: "m-2", InvocationID: "inv-1", Rank: 1},
	} {
		r := recalls[i]
		if r.Agent != want.Agent || r.MemoryID != want.MemoryID || r.InvocationID != want.InvocationID || r.Rank != want.Rank {
			t.Errorf("recall %d = %+v, want %+v", i, r, want)
		}
	}
}

// TestSearchSkipsAMemoryWithoutAnID: a memory mem0 returned with no id has nothing to be
// counted against; the others keep the rank they held in the answer.
func TestSearchSkipsAMemoryWithoutAnID(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{Memory: "no id", UserID: "a-refiner"},
		{ID: "m-2", Memory: "has an id", UserID: "a-refiner"},
	})
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	callTool(t, url, 1, "search_memories", map[string]any{"query": "x"})

	recalls, err := log.RecallsByInvocation(context.Background(), "inv-1")
	if err != nil {
		t.Fatalf("read recalls: %v", err)
	}
	if len(recalls) != 1 || recalls[0].MemoryID != "m-2" || recalls[0].Rank != 1 {
		t.Errorf("recalls = %+v, want only m-2 at rank 1", recalls)
	}
}

// TestSearchAnswersWhenTheRecallWriteCannotComplete: recording is a side effect of the search
// and never part of its answer. The recall table is dropped under the store, so the recall
// write fails while the search's own row still lands, and the agent still gets its memories.
func TestSearchAnswersWhenTheRecallWriteCannotComplete(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the build runs on tuesdays", UserID: "a-refiner"},
	})
	dir := t.TempDir()
	log, err := activity.Open(dir)
	if err != nil {
		t.Fatalf("open activity log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })

	raw, err := sql.Open("sqlite", filepath.Join(dir, "memory.db"))
	if err != nil {
		t.Fatalf("open the database a second way: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`DROP TABLE recall`); err != nil {
		t.Fatalf("drop recall: %v", err)
	}

	url := serveAgent(t, mem0Srv.client(), log)
	got := callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"})

	if !strings.Contains(string(got), "the build runs on tuesdays") || strings.Contains(string(got), `"isError":true`) {
		t.Errorf("search answered %s, want the memory it found, unchanged by the failed recall write", got)
	}
	if n := len(rows(t, log, "a-refiner")); n != 1 {
		t.Errorf("activity rows = %d, want the search's own row still written", n)
	}
}

// TestSearchThatFailsRecordsNoRecall: a search mem0 did not answer returned no memory, so
// there is nothing to count as recalled.
func TestSearchThatFailsRecordsNoRecall(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusInternalServerError, nil)
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	toolErrorText(t, callTool(t, url, 1, "search_memories", map[string]any{"query": "build day"}))

	if got := recallCounts(t, log, "a-refiner", "m-1"); got["m-1"] != 0 {
		t.Errorf("recall count = %d, want none for a search that failed", got["m-1"])
	}
}

// TestListRecordsNoRecall: the browse is not a search, so the memories it lists are not
// counted as reached for.
func TestListRecordsNoRecall(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{aMemory("the build runs on tuesdays")})
	log := openLog(t)
	url := serveAgent(t, mem0Srv.client(), log)

	memoriesIn(t, callTool(t, url, 1, "list_memories", nil))

	if got := recallCounts(t, log, "a-refiner", "m-1"); got["m-1"] != 0 {
		t.Errorf("recall count = %d, want none for a list", got["m-1"])
	}
}

// TestOperatorSearchRecordsNoRecall: an operator searching an agent's memory is not that
// agent reaching for its own, so the mirror writes no recall for anyone.
func TestOperatorSearchRecordsNoRecall(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the build runs on tuesdays", UserID: "a-target"},
	})
	log := openLog(t)
	url := serveVisible(t, mem0Srv.client(), log)

	memoriesIn(t, callTool(t, url, 1, "search_agent_memories", map[string]any{
		"agent": "a-target", "query": "build day",
	}))

	if got := recallCounts(t, log, "a-target", "m-1"); got["m-1"] != 0 {
		t.Errorf("recall count for the target = %d, want none from an operator's search", got["m-1"])
	}
}

// ptr is a score, which only a search result has.
func ptr(v float64) *float64 { return &v }

// -- exclusion and dreamers ---------------------------------------------------------

// fakeExclusions is an ExclusionReader: the agents it names are excluded, and err, when
// set, is what every read answers.
type fakeExclusions struct {
	excluded map[string]bool
	err      error
}

func (f fakeExclusions) IsExcluded(_ context.Context, agent string) (bool, error) {
	return f.excluded[agent], f.err
}

// memoryToolCalls is one call of each of the three agent memory tools.
var memoryToolCalls = []struct {
	tool string
	args map[string]any
}{
	{"add_memory", map[string]any{"content": "the build runs on tuesdays"}},
	{"search_memories", map[string]any{"query": "which day is the build"}},
	{"list_memories", nil},
}

func TestExcludedAgentIsRefusedEveryMemoryTool(t *testing.T) {
	for _, tc := range memoryToolCalls {
		t.Run(tc.tool, func(t *testing.T) {
			mem, log := newFakeMem0(t), openLog(t)
			srv := httptest.NewServer(NewHandler("0.1.0", agentResolver(), mem.client(), log, nil, nil, nil,
				fakeExclusions{excluded: map[string]bool{"a-refiner": true}}))
			t.Cleanup(srv.Close)

			if got := toolErrorText(t, callTool(t, srv.URL, 1, tc.tool, tc.args)); got != "memory is turned off for this agent" {
				t.Errorf("refusal = %q", got)
			}
			if reqs := mem.requests(); len(reqs) != 0 {
				t.Errorf("mem0 saw %d requests, want none", len(reqs))
			}
			if es := rows(t, log, "a-refiner"); len(es) != 1 || es[0].Tool != tc.tool || es[0].OK {
				t.Errorf("activity rows = %+v, want one failed %s row", es, tc.tool)
			}
		})
	}
}

func TestSettingsReadErrorFailsClosed(t *testing.T) {
	for _, tc := range memoryToolCalls {
		t.Run(tc.tool, func(t *testing.T) {
			mem, log := newFakeMem0(t), openLog(t)
			srv := httptest.NewServer(NewHandler("0.1.0", agentResolver(), mem.client(), log, nil, nil, nil,
				fakeExclusions{err: errors.New("db is gone")}))
			t.Cleanup(srv.Close)

			if got := toolErrorText(t, callTool(t, srv.URL, 1, tc.tool, tc.args)); got != "memory settings unavailable" {
				t.Errorf("refusal = %q", got)
			}
			if reqs := mem.requests(); len(reqs) != 0 {
				t.Errorf("mem0 saw %d requests, want none", len(reqs))
			}
			if es := rows(t, log, "a-refiner"); len(es) != 1 || es[0].OK {
				t.Errorf("activity rows = %+v, want one failed row", es)
			}
		})
	}
}

func TestNilExclusionReaderExcludesNobody(t *testing.T) {
	mem, log := newFakeMem0(t), openLog(t)
	url := serveAgent(t, mem.client(), log)

	callTool(t, url, 1, "list_memories", nil)
	if reqs := mem.requests(); len(reqs) != 1 {
		t.Errorf("mem0 saw %d requests, want 1", len(reqs))
	}
}
