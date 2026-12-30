package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// The caller every route here is judged on: an operator with a credential of their own,
// which is the only identity these reads are ever answered from (ruling C5). The header
// names are written as literals because they are the wire contract the hub writes, and a
// test that read them from the same constants the handler uses could not notice a rename.
const (
	callerToken  = "tok-operator"
	callerHeader = "X-Ainsel-Credential"
	contextHead  = "X-Ainsel-Context"
)

// callerContext is what the hub writes in X-Ainsel-Context for a user's request, in its own
// encoding: base64url without padding over the caller's JSON.
var callerContext = contextFor(hub.Caller{PluginID: "memory", Kind: "user", Sub: "u-1", Username: "op"})

// contextFor encodes a caller the way the hub does, so a test can be about a caller of its
// own — an agent's, or one with no kind at all — instead of only the operator these routes
// usually answer.
func contextFor(c hub.Caller) string {
	raw, err := json.Marshal(c)
	if err != nil {
		panic("api test: the caller is marshable by construction: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// -- the handler under test ---------------------------------------------------------

// newAPI is the console API as the plugin mounts it: the hub reads, the mem0 server, the
// activity log, and the answer to which agents this caller may read.
func newAPI(t *testing.T, h hubapi.Hub, mem *mem0.Client, log *activity.Store, vis visibility.Checker) http.Handler {
	t.Helper()
	return NewMemory(h, mem, log, vis)
}

// get asks the API as the operator above: credential and caller both on the request.
func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	return getAs(t, h, path, callerToken, callerContext)
}

// getAs is the same request with the two headers named, so a test can be a request with
// neither — the standalone case, and the case the backend rule exists for.
func getAs(t *testing.T, h http.Handler, path, credential, caller string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if credential != "" {
		req.Header.Set(callerHeader, credential)
	}
	if caller != "" {
		req.Header.Set(contextHead, caller)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decode reads a route's answer, and complains about a body that is not the JSON the route
// promises — including a body that is empty, which is what a handler that wrote no status
// leaves behind.
func decode(t *testing.T, rec *httptest.ResponseRecorder, out any) {
	t.Helper()

	if rec.Body.Len() == 0 {
		t.Fatalf("status %d with an empty body, want a JSON answer", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatalf("decode the answer (status %d, body %q): %v", rec.Code, rec.Body.String(), err)
	}
}

// errorBody is what a failed route answers with: the one field the console reads.
type errorBody struct {
	Error string `json:"error"`
}

// wantError checks the status and the message of a failure, together: the console shows the
// message, so a test that checked only the status would let "mem0 unreachable" become
// "internal error" unnoticed.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, message string) {
	t.Helper()

	var body errorBody
	decode(t, rec, &body)
	if rec.Code != status {
		t.Fatalf("status %d (%q), want %d", rec.Code, body.Error, status)
	}
	if body.Error != message {
		t.Errorf("error is %q, want %q", body.Error, message)
	}
}

// -- the mem0 server the routes read ------------------------------------------------

// mem0Call is one request the fake server was sent.
type mem0Call struct {
	method string
	path   string
	query  url.Values
	body   map[string]any
}

// fakeMem0 is a mem0 server for a test to point the routes at. It answers memory
// lists in the {"results": [...]} envelope and entity aggregates as a bare array,
// and keeps every request it was sent.
type fakeMem0 struct {
	srv *httptest.Server

	mu    sync.Mutex
	calls []mem0Call

	status   int
	memories []mem0.Memory
	entities []mem0.Entity
}

func newFakeMem0(t *testing.T) *fakeMem0 {
	f := &fakeMem0{status: http.StatusOK, entities: []mem0.Entity{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		call := mem0Call{method: r.Method, path: r.URL.Path, query: r.URL.Query()}
		_ = json.Unmarshal(raw, &call.body)

		f.mu.Lock()
		f.calls = append(f.calls, call)
		status, memories, entities := f.status, f.memories, f.entities
		f.mu.Unlock()

		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/entities" {
			_ = json.NewEncoder(w).Encode(entities)
			return
		}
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

func (f *fakeMem0) answerEntities(entities []mem0.Entity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entities = entities
}

func (f *fakeMem0) client() *mem0.Client {
	return mem0.New(f.srv.URL, "", nil)
}

// requests returns every request the fake got, oldest first.
func (f *fakeMem0) requests() []mem0Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mem0Call(nil), f.calls...)
}

// -- the answers, as the console reads them ------------------------------------------

type memoriesAnswer struct {
	Agent    string `json:"agent"`
	Memories []struct {
		ID     string   `json:"id"`
		Agent  string   `json:"agent"`
		Memory string   `json:"memory"`
		Score  *float64 `json:"score"`

		Recalls        int        `json:"recalls"`
		LastRecalledAt *time.Time `json:"lastRecalledAt"`
	} `json:"memories"`
	RecallTrackingSince *time.Time `json:"recallTrackingSince"`
}

type summariesAnswer struct {
	Since  time.Time `json:"since"`
	Agents []struct {
		Agent    string     `json:"agent"`
		Name     string     `json:"name"`
		Searches int        `json:"searches"`
		Stores   int        `json:"stores"`
		Lists    int        `json:"lists"`
		LastUsed *time.Time `json:"lastUsed"`
		Memories int        `json:"memories"`
	} `json:"agents"`
}

// -- the memories route -------------------------------------------------------------

// TestMemoriesListsOneAgentsMemories is the plain browse: no query means the page of what
// is stored, filed under the agent the caller named — and never under anybody else.
func TestMemoriesListsOneAgentsMemories(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the deploy is on Fridays", UserID: "a-refiner"},
		{ID: "m-2", Memory: "the hub is Go", UserID: "a-refiner"},
	})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer memoriesAnswer
	decode(t, rec, &answer)
	if answer.Agent != "a-refiner" {
		t.Errorf("agent is %q, want a-refiner", answer.Agent)
	}
	if len(answer.Memories) != 2 || answer.Memories[0].Memory != "the deploy is on Fridays" {
		t.Fatalf("memories are %+v, want the two stored", answer.Memories)
	}
	// The user_id mem0 knows a memory by is the agent's resource id (ruling M1), and the
	// console reads it back as the agent — the field name "user_id" belongs to mem0.
	if answer.Memories[0].Agent != "a-refiner" {
		t.Errorf("memory agent is %q, want a-refiner", answer.Memories[0].Agent)
	}

	call := mem0Srv.last(t)
	if call.method != http.MethodGet || call.path != "/memories" {
		t.Fatalf("mem0 got %s %s, want GET /memories", call.method, call.path)
	}
	if got := call.query.Get("user_id"); got != "a-refiner" {
		t.Errorf("mem0 was asked for user_id %q, want a-refiner", got)
	}
	if got := call.query.Get("limit"); got != "20" {
		t.Errorf("mem0 was asked for limit %q, want the default 20", got)
	}
}

// TestMemoriesCarryRecallStats is the point of the recall log on this page: each memory
// says how often this agent has reached for it, and a memory it never did says so in
// numbers (zero, null) rather than by being absent.
func TestMemoriesCarryRecallStats(t *testing.T) {
	log := openLog(t)
	at := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	// Two searches, so two calls: one search that returned a memory twice is one recall.
	for i, when := range []time.Time{at, at.Add(time.Hour)} {
		if err := log.RecordRecalls(context.Background(), []activity.Recall{
			{Agent: "a-refiner", MemoryID: "m-1", InvocationID: fmt.Sprintf("i-%d", i), Rank: 1, At: when},
		}); err != nil {
			t.Fatalf("record recalls: %v", err)
		}
	}

	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{
		{ID: "m-1", Memory: "the deploy is on Fridays", UserID: "a-refiner"},
		{ID: "m-2", Memory: "the hub is Go", UserID: "a-refiner"},
	})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), log, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer memoriesAnswer
	decode(t, rec, &answer)
	if len(answer.Memories) != 2 {
		t.Fatalf("memories are %+v, want two", answer.Memories)
	}
	if got := answer.Memories[0]; got.Recalls != 2 || got.LastRecalledAt == nil || !got.LastRecalledAt.Equal(at.Add(time.Hour)) {
		t.Errorf("m-1 is %+v, want 2 recalls, the last an hour after the first", got)
	}
	since, err := log.RecallTrackingSince(context.Background())
	if err != nil {
		t.Fatalf("read the tracking start: %v", err)
	}
	if answer.RecallTrackingSince == nil || !answer.RecallTrackingSince.Equal(since) {
		t.Errorf("recallTrackingSince = %v, want the store's stamp %v", answer.RecallTrackingSince, since)
	}
	if !strings.Contains(rec.Body.String(), `"recalls":0,"lastRecalledAt":null`) {
		t.Errorf("body %q: the unrecalled memory should say recalls 0 and a null lastRecalledAt", rec.Body.String())
	}
}

// TestMemoriesWithoutAStoreStillAnswer keeps the page working without a DATA_DIR: the
// memories matter more than their counts, so no store means zeros, not an error.
func TestMemoriesWithoutAStoreStillAnswer(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "x", UserID: "a-refiner"}})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer memoriesAnswer
	decode(t, rec, &answer)
	if len(answer.Memories) != 1 || answer.Memories[0].Recalls != 0 || answer.Memories[0].LastRecalledAt != nil {
		t.Errorf("memories are %+v, want one with zero recalls", answer.Memories)
	}
	if !strings.Contains(rec.Body.String(), `"recallTrackingSince":null`) {
		t.Errorf("body %q: with no store the tracking start should be null", rec.Body.String())
	}
}

// TestMemoriesSearchesWhenAQueryArrives is the other half of the one route: the same
// parameter set, and a query turns the browse into the semantic search.
func TestMemoriesSearchesWhenAQueryArrives(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	score := 0.82
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "Fridays", UserID: "a-refiner", Score: &score}})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner&q=when+do+we+deploy&limit=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer memoriesAnswer
	decode(t, rec, &answer)
	if len(answer.Memories) != 1 || answer.Memories[0].Score == nil || *answer.Memories[0].Score != 0.82 {
		t.Fatalf("memories are %+v, want the one hit with its relevance", answer.Memories)
	}

	call := mem0Srv.last(t)
	if call.method != http.MethodPost || call.path != "/search" {
		t.Fatalf("mem0 got %s %s, want POST /search", call.method, call.path)
	}
	if got := call.body["query"]; got != "when do we deploy" {
		t.Errorf("mem0 got query %v, want %q", got, "when do we deploy")
	}
	if got := call.body["user_id"]; got != "a-refiner" {
		t.Errorf("mem0 got user_id %v, want a-refiner", got)
	}
	// top_k is a JSON number, which decodes as a float64.
	if got := call.body["top_k"]; got != float64(5) {
		t.Errorf("mem0 got top_k %v, want 5", got)
	}
}

// TestMemoriesRefusesARequestItCannotScope is the shape of a bad request: no agent means no
// scope, and a route that guessed one would be answering a question nobody asked — and a
// limit that is not a number is a caller that means something the route cannot do.
func TestMemoriesRefusesARequestItCannotScope(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "anything", UserID: "a-refiner"}})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	for _, want := range []struct {
		path    string
		message string
	}{
		{"/api/memories", "an agent is required"},
		{"/api/memories?agent=a-refiner&limit=many", "invalid limit"},
	} {
		rec := get(t, h, want.path)
		wantError(t, rec, http.StatusBadRequest, want.message)
	}
	if calls := mem0Srv.requests(); len(calls) != 0 {
		t.Errorf("mem0 got %d requests, want none: a refused request asks for nothing", len(calls))
	}
}

// TestAnUnreadableAgentHasNoMemoriesHere is review focus 3 on the console's route: an agent
// the caller was not granted answers as an empty list — the same body an agent with nothing
// stored gets — and mem0 is never asked.
func TestAnUnreadableAgentHasNoMemoriesHere(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "not for you", UserID: "a-hidden"}})
	h := newAPI(t, visibleHub("a-hidden"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/memories?agent=a-hidden")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: an agent you cannot read is an empty list, not an error", rec.Code)
	}

	var answer memoriesAnswer
	decode(t, rec, &answer)
	if answer.Memories == nil {
		t.Error(`memories is null, want an empty list: the console maps over it`)
	}
	if len(answer.Memories) != 0 {
		t.Errorf("memories are %+v, want none", answer.Memories)
	}
	if calls := mem0Srv.requests(); len(calls) != 0 {
		t.Errorf("mem0 got %d requests, want none", len(calls))
	}
}

// TestAnAgentTheHubNoLongerListsHasNoMemoriesHere is the reachable stale id: the
// hub's visibility route answers from the grant alone, so an agent that was
// deleted while its grant lingered still reads as visible. That is not the same
// as still being an agent — and the route must not ask mem0 about a name nobody
// can name anymore, which is what a bookmarked ?agent= link hands it. The answer
// is the one an unknown agent always gets: an empty list, and no read.
func TestAnAgentTheHubNoLongerListsHasNoMemoriesHere(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "belonged to someone", UserID: "gone"}})
	// "gone" is granted to the caller and absent from the hub's list: the checker
	// is what lets it through, the list is what cuts it.
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil,
		visibility.AllowList{Agents: []string{"a-refiner", "gone"}})

	rec := get(t, h, "/api/memories?agent=gone")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: an agent the hub does not list is an empty list, not an error", rec.Code)
	}

	var answer memoriesAnswer
	decode(t, rec, &answer)
	if answer.Agent != "gone" {
		t.Errorf("agent is %q, want gone echoed back", answer.Agent)
	}
	if answer.Memories == nil {
		t.Error(`memories is null, want an empty list: the console maps over it`)
	}
	if len(answer.Memories) != 0 {
		t.Errorf("memories are %+v, want none", answer.Memories)
	}
	// The assertion that makes the empty answer mean something: the emptiness is
	// the route refusing to ask, not a mem0 that answered with nothing.
	if calls := mem0Srv.requests(); len(calls) != 0 {
		t.Errorf("mem0 got %d requests, want none: %v", len(calls), calls)
	}
}

// TestMemoriesAsksMem0ForAnAgentWithoutAHub holds the standalone case: with no
// hub there is no list to be absent from, so visibility is all the route has —
// and it must not turn a readable agent into an empty answer because the hub it
// never had says nothing.
func TestMemoriesAsksMem0ForAnAgentWithoutAHub(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "still here", UserID: "a-refiner"}})
	h := newAPI(t, nil, mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer memoriesAnswer
	decode(t, rec, &answer)
	if len(answer.Memories) != 1 {
		t.Errorf("memories are %+v, want the one stored", answer.Memories)
	}
	if calls := mem0Srv.requests(); len(calls) != 1 {
		t.Errorf("mem0 got %d requests, want 1", len(calls))
	}
}

// TestMemoriesWhenMem0IsDown is review focus 1 on this route: the view says what is
// missing, in words the page can show, rather than rendering an empty list that reads like
// an agent that remembers nothing.
func TestMemoriesWhenMem0IsDown(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusServiceUnavailable, nil)
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/memories?agent=a-refiner")
	wantError(t, rec, http.StatusBadGateway, "mem0 unreachable")
}

// TestMemoriesWithoutACredentialIsRefused is the backend rule: a request nobody is behind
// gets nothing, because the only answer left to give would be from the plugin's own
// identity — which sees every agent.
func TestMemoriesWithoutACredentialIsRefused(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusOK, []mem0.Memory{{ID: "m-1", Memory: "anything", UserID: "a-refiner"}})
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := getAs(t, h, "/api/memories?agent=a-refiner", "", callerContext)
	wantError(t, rec, http.StatusUnauthorized, "missing credential")
	if calls := mem0Srv.requests(); len(calls) != 0 {
		t.Errorf("mem0 got %d requests, want none", len(calls))
	}
}

// -- what a hub failure is answered with -----------------------------------------------

// TestAnExpiredCredentialIsAnsweredAsOne is the difference between a hub that is working and a
// hub that has thrown the caller's key away. The route's own guard passed — a credential did
// arrive — and what failed is the read the plugin made with it: the hub no longer accepts it.
// "hub unavailable" sent the console to wait for a service that was fine and the operator to
// look at a hub that was answering perfectly; a 401 with a credential-shaped reason is the
// answer the caller can act on, which is a fresh credential.
func TestAnExpiredCredentialIsAnsweredAsOne(t *testing.T) {
	rec := httptest.NewRecorder()
	// Wrapped the way the real client wraps a hub status, so this fails if the mapping ever
	// stops unwrapping.
	writeFailure(rec, fmt.Errorf("hubapi: cannot list agents: %w", &hub.StatusError{Code: http.StatusUnauthorized}))
	wantError(t, rec, http.StatusUnauthorized, "credential expired")
}

// TestAHubRefusalIsStillTheCallersOwnAnswer holds the neighbouring branch in place while the
// one above is added: 403 is the hub working and saying this caller may not see it, which is
// the caller's answer rather than a failure, and it must not be swept into the new one.
func TestAHubRefusalIsStillTheCallersOwnAnswer(t *testing.T) {
	rec := httptest.NewRecorder()
	writeFailure(rec, &hub.StatusError{Code: http.StatusForbidden})
	wantError(t, rec, http.StatusForbidden, "forbidden")
}

// -- the summaries route -----------------------------------------------------------

// TestSummariesNamesEveryReadableAgent is the overview's list: the agents with rows in the
// log counted, the ones without them listed anyway, and the ones this caller may not read
// not named at all — not even as a row of zeros.
func TestSummariesNamesEveryReadableAgent(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-time.Hour)})
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-time.Minute)})
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "add_memory", OK: true, At: time.Now().Add(-time.Minute)})
	seed(t, log, activity.Entry{Agent: "a-hidden", Tool: "add_memory", OK: true, At: time.Now().Add(-time.Minute)})

	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-refiner"}, {ID: "a-quiet"}, {ID: "a-hidden"}}}
	mem0Srv := newFakeMem0(t)
	mem0Srv.answerEntities([]mem0.Entity{{ID: "a-refiner", Type: "user", TotalMemories: 5}})
	h := newAPI(t, hubf, mem0Srv.client(), log, visibility.AllowList{Agents: []string{"a-refiner", "a-quiet"}})

	rec := get(t, h, "/api/summaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer summariesAnswer
	decode(t, rec, &answer)

	// In the hub's order, and every readable agent present — a-quiet included, because the
	// overview is about the agents, not about the ones that happen to have used memory.
	want := []string{"a-refiner", "a-quiet"}
	if len(answer.Agents) != len(want) {
		t.Fatalf("agents are %+v, want %v", answer.Agents, want)
	}
	for i, name := range want {
		if answer.Agents[i].Agent != name {
			t.Fatalf("agents[%d] is %q, want %q", i, answer.Agents[i].Agent, name)
		}
	}
	if got := answer.Agents[0]; got.Searches != 2 || got.Stores != 1 || got.Lists != 0 {
		t.Errorf("a-refiner counts are %+v, want 2 searches, 1 store, 0 lists", got)
	}
	if answer.Agents[0].Memories != 5 {
		t.Errorf("a-refiner memories = %d, want 5 from mem0", answer.Agents[0].Memories)
	}
	if answer.Agents[0].LastUsed == nil {
		t.Error("a-refiner lastUsed is null, want its most recent call")
	}
	// An agent with no rows is a row of zeros and a null lastUsed — "never", which the UI
	// must be able to tell apart from a call it did not count.
	if quiet := answer.Agents[1]; quiet.Searches != 0 || quiet.LastUsed != nil {
		t.Errorf("a-quiet is %+v, want zeros and a null lastUsed", quiet)
	}
	if answer.Agents[1].Memories != 0 {
		t.Errorf("a-quiet memories = %d, want 0 when absent from mem0 entities", answer.Agents[1].Memories)
	}

	// The hub was asked as the caller, and the whole list was asked about — the invisible
	// agent is dropped from the answer, not from the question.
	if !calledWith(hubf.Calls, "ListAgents", callerToken) {
		t.Errorf("hub calls are %q, want ListAgents with the caller's credential", hubf.Calls)
	}
}

// TestSummariesLabelsAgentsWithTheirDisplayNames: the picker shows what the operator calls
// an agent, not its id. The id stays the identity (`agent`); `name` is the hub's display
// name, and empty — never the id copied in — when the hub gave none, so the console can
// tell "no name" from a name that happens to look like an id.
func TestSummariesLabelsAgentsWithTheirDisplayNames(t *testing.T) {
	log := openLog(t)
	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-5950e4c3", Name: "apps-refiner"}, {ID: "a-9f21b0aa"}}}
	h := newAPI(t, hubf, newFakeMem0(t).client(), log, visibility.AllowList{Agents: []string{"a-5950e4c3", "a-9f21b0aa"}})

	rec := get(t, h, "/api/summaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer summariesAnswer
	decode(t, rec, &answer)
	if len(answer.Agents) != 2 {
		t.Fatalf("agents are %+v, want both", answer.Agents)
	}
	if got := answer.Agents[0]; got.Agent != "a-5950e4c3" || got.Name != "apps-refiner" {
		t.Errorf("agents[0] is %+v, want id a-5950e4c3 named apps-refiner", got)
	}
	if got := answer.Agents[1]; got.Agent != "a-9f21b0aa" || got.Name != "" {
		t.Errorf("agents[1] is %+v, want id a-9f21b0aa with no name", got)
	}
	if !strings.Contains(rec.Body.String(), `"name":""`) {
		t.Errorf("body %q: an unnamed agent should still carry the name field, empty", rec.Body.String())
	}
}

// TestSummariesIgnoresAnAgentTheHubNoLongerLists is the acceptance case for a
// stale activity-log id, and it holds by construction rather than by a filter:
// Summaries counts over the names it was handed, and the names it is handed come
// from the hub's list — never from the log. So a row left behind by an agent that
// has since been deleted cannot become a picker option. This passed before this
// change and must keep passing; it is here so that whoever next widens the
// overview's source notices they are breaking it.
func TestSummariesIgnoresAnAgentTheHubNoLongerLists(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-time.Minute)})
	// "gone" used memory, and the log still says so. It is no longer an agent.
	seed(t, log, activity.Entry{Agent: "gone", Tool: "add_memory", OK: true, At: time.Now().Add(-time.Minute)})

	// Granted to the caller, so it is the hub's list and not the checker that cuts it.
	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-refiner"}}}
	h := newAPI(t, hubf, newFakeMem0(t).client(), log, visibility.AllowList{Agents: []string{"a-refiner", "gone"}})

	rec := get(t, h, "/api/summaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer summariesAnswer
	decode(t, rec, &answer)
	if len(answer.Agents) != 1 || answer.Agents[0].Agent != "a-refiner" {
		t.Fatalf("agents are %+v, want only a-refiner: a name the hub no longer lists is not an agent", answer.Agents)
	}
}

// TestSummariesSinceWindow bounds the activity counts: a call outside the window is
// not counted, and an agent whose only call is outside it has no activity in the answer.
func TestSummariesSinceWindow(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-24 * time.Hour)})
	seed(t, log, activity.Entry{Agent: "a-quiet", Tool: "add_memory", OK: true, At: time.Now().Add(-10 * 24 * time.Hour)})

	h := newAPI(t, visibleHub("a-refiner", "a-quiet"), newFakeMem0(t).client(), log,
		visibility.AllowList{Agents: []string{"a-refiner", "a-quiet"}})

	rec := get(t, h, "/api/summaries?since=7d")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer summariesAnswer
	decode(t, rec, &answer)
	if len(answer.Agents) != 2 {
		t.Fatalf("agents are %+v, want both", answer.Agents)
	}
	// A day ago is inside a week; ten days ago is not.
	if refiner := answer.Agents[0]; refiner.Searches != 1 || refiner.LastUsed == nil {
		t.Errorf("a-refiner is %+v, want the one call inside the week", refiner)
	}
	if quiet := answer.Agents[1]; quiet.Stores != 0 || quiet.LastUsed != nil {
		t.Errorf("a-quiet is %+v, want nothing counted and no lastUsed", quiet)
	}
	if answer.Since.After(time.Now().Add(-6 * 24 * time.Hour)) {
		t.Errorf("since is %s, want about a week back", answer.Since.Format(time.RFC3339))
	}
}

// TestSummariesMemoryCountsComeFromEntities separates stored memories from
// activity: an agent entity row is not a user memory count, and an agent with
// activity but no user entity has zero memories.
func TestSummariesMemoryCountsComeFromEntities(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-active", Tool: "add_memory", OK: true, At: time.Now()})
	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-active"}, {ID: "a-stored"}}}
	mem0Srv := newFakeMem0(t)
	mem0Srv.answerEntities([]mem0.Entity{
		{ID: "a-stored", Type: "user", TotalMemories: 4},
		{ID: "a-active", Type: "agent", TotalMemories: 99},
	})
	h := newAPI(t, hubf, mem0Srv.client(), log, visibility.AllowList{Agents: []string{"a-active", "a-stored"}})

	rec := get(t, h, "/api/summaries")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer summariesAnswer
	decode(t, rec, &answer)
	if len(answer.Agents) != 2 || answer.Agents[0].Memories != 0 || answer.Agents[1].Memories != 4 {
		t.Errorf("agents are %+v, want zero for a-active and four for a-stored", answer.Agents)
	}
	calls := mem0Srv.requests()
	if len(calls) != 1 || calls[0].method != http.MethodGet || calls[0].path != "/entities" {
		t.Errorf("mem0 calls are %+v, want one GET /entities and no memory list", calls)
	}
}

// TestSummariesMem0CountFailure surfaces an unknown count instead of quietly
// disabling every agent as though mem0 held nothing.
func TestSummariesMem0CountFailure(t *testing.T) {
	mem0Srv := newFakeMem0(t)
	mem0Srv.answer(http.StatusBadGateway, nil)
	h := newAPI(t, visibleHub("a-refiner"), mem0Srv.client(), openLog(t), visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/summaries")
	wantError(t, rec, http.StatusBadGateway, "mem0 unreachable")
}

// TestSummariesWithoutMem0 distinguishes an unconfigured count source from an
// agent that genuinely has no memories.
func TestSummariesWithoutMem0(t *testing.T) {
	h := newAPI(t, visibleHub("a-refiner"), nil, openLog(t), visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/summaries")
	wantError(t, rec, http.StatusServiceUnavailable, "mem0 is not configured")
}

// TestSummariesRefusesAMomentItCannotRead: a window the route cannot parse is refused, not
// answered from the default. A page that asked for a week and was handed a month would be
// showing its reader a number nobody asked for.
func TestSummariesRefusesAMomentItCannotRead(t *testing.T) {
	h := newAPI(t, visibleHub("a-refiner"), nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/summaries?since=last+tuesday")
	wantError(t, rec, http.StatusBadRequest, "invalid since")
}

// TestSummariesWithoutACredentialIsRefused holds the same line as the memories route: no
// caller, no answer.
func TestSummariesWithoutACredentialIsRefused(t *testing.T) {
	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-refiner"}}}
	h := newAPI(t, hubf, nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := getAs(t, h, "/api/summaries", "", callerContext)
	wantError(t, rec, http.StatusUnauthorized, "missing credential")
	if len(hubf.Calls) != 0 {
		t.Errorf("hub calls are %q, want none", hubf.Calls)
	}
}

// -- the fixtures the routes are read against ---------------------------------------

// visibleHub is the hub holding the named agents — enough for the routes that only list
// them, since which of them the caller may read is the checker's answer.
func visibleHub(agents ...string) *hubapi.Fake {
	fake := &hubapi.Fake{}
	for _, a := range agents {
		fake.Agents = append(fake.Agents, hubapi.Agent{ID: a})
	}
	return fake
}

// openLog opens the activity log in a directory of the test's own.
func openLog(t *testing.T) *activity.Store {
	t.Helper()

	log, err := activity.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open activity log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })
	return log
}

// seed writes a row directly, for the case where the log already holds the history a read
// is about — as opposed to the rows a tool call leaves behind.
func seed(t *testing.T, log *activity.Store, e activity.Entry) {
	t.Helper()

	if err := log.Record(context.Background(), e); err != nil {
		t.Fatalf("seed the log: %v", err)
	}
}

// calledWith reports whether the fake hub was asked for one of its methods with the
// credential named — the check that a read went out as the caller who asked and not as the
// plugin, which would see every agent.
func calledWith(calls []string, method, credential string) bool {
	for _, c := range calls {
		if strings.HasPrefix(c, method) && strings.Contains(c, `"`+credential+`"`) {
			return true
		}
	}
	return false
}

// lastCall is the fake mem0's most recent request, and the test's complaint if there was
// not exactly one.
func (f *fakeMem0) last(t *testing.T) mem0Call {
	t.Helper()

	calls := f.requests()
	if len(calls) != 1 {
		t.Fatalf("mem0 got %d requests, want exactly 1", len(calls))
	}
	return calls[0]
}
