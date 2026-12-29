package api

import (
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// -- the answer, as the console reads it ----------------------------------------------

type activityAnswer struct {
	Source  string `json:"source"`
	Entries []struct {
		ID           int64     `json:"id"`
		Agent        string    `json:"agent"`
		InvocationID string    `json:"invocationId"`
		Tool         string    `json:"tool"`
		Text         string    `json:"text"`
		ResultCount  int       `json:"resultCount"`
		OK           bool      `json:"ok"`
		Error        string    `json:"error"`
		At           time.Time `json:"at"`
	} `json:"entries"`
}

// -- the routes ------------------------------------------------------------------------

// TestInvocationActivityComesFromThePluginLog is the case review focus 5 rules out for a
// run the plugin saw: the rows the tool calls left behind answer first, in the order the
// calls happened, and the transcript is never asked for — the log is what the plugin
// knows for itself, and a run it watched needs no reconstruction.
func TestInvocationActivityComesFromThePluginLog(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", InvocationID: "inv-1", Tool: "search_memories", Text: "deploy env", ResultCount: 2, OK: true, At: time.Now().Add(-2 * time.Minute)})
	seed(t, log, activity.Entry{Agent: "a-refiner", InvocationID: "inv-1", Tool: "add_memory", Text: "deploys go Fridays", ResultCount: 1, OK: true, At: time.Now().Add(-time.Minute)})
	// Another run's row: the view is of one invocation, and that is the filter.
	seed(t, log, activity.Entry{Agent: "a-refiner", InvocationID: "inv-other", Tool: "list_memories", OK: true, At: time.Now()})

	hubf := &hubapi.Fake{Invocations: map[string]string{"inv-1": "a-refiner"}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer activityAnswer
	decode(t, rec, &answer)
	if answer.Source != "plugin" {
		t.Errorf("source is %q, want plugin: the log has this run", answer.Source)
	}
	if len(answer.Entries) != 2 {
		t.Fatalf("entries are %+v, want the two rows of this run", answer.Entries)
	}
	if got := answer.Entries[0]; got.Tool != "search_memories" || got.Text != "deploy env" || got.ResultCount != 2 || !got.OK {
		t.Errorf("entries[0] is %+v, want the first call of the run", got)
	}
	if answer.Entries[0].InvocationID != "inv-1" || answer.Entries[0].Agent != "a-refiner" {
		t.Errorf("entries[0] is %+v, want it to name its run and agent", answer.Entries[0])
	}
	// The transcript is the fallback, not a second opinion: asked every time, it
	// would double the hub reads and could contradict the log the plugin wrote.
	if calledWith(hubf.Calls, "Conversation", callerToken) {
		t.Errorf("hub calls are %q, want no Conversation read when the log answers", hubf.Calls)
	}
}

// TestInvocationActivityFallsBackToTheTranscript is review focus 5: a run from before
// the plugin (or from an agent still on the old mem0 MCP server) has no rows here, and
// the view says so by its source and reconstructs the calls from the transcript — the
// fixture is a trimmed real conversations response whose tool calls carry the old
// server's mcp__mem0__ names.
func TestInvocationActivityFallsBackToTheTranscript(t *testing.T) {
	body, err := os.ReadFile("../../internal/transcript/testdata/conversation.json")
	if err != nil {
		t.Fatalf("read the transcript fixture: %v", err)
	}
	hubf := &hubapi.Fake{
		Invocations: map[string]string{"inv-8f2a41c7": "a-5950e4c3"},
		Conversations: map[string][]byte{
			"inv-8f2a41c7": body,
		},
	}
	h := newAPI(t, hubf, nil, openLog(t), visibility.AllowList{Agents: []string{"a-5950e4c3"}})

	rec := get(t, h, "/api/invocations/inv-8f2a41c7/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer activityAnswer
	decode(t, rec, &answer)
	if answer.Source != "transcript" {
		t.Errorf("source is %q, want transcript: the log never saw this run", answer.Source)
	}
	// The fixture holds three memory calls — search, add, list — and one non-memory
	// call (bash) that must not appear.
	wantTools := []string{"mcp__mem0__search_memories", "mcp__mem0__add_memory", "mcp__mem0__list_memories"}
	if len(answer.Entries) != len(wantTools) {
		t.Fatalf("entries are %+v, want the %d memory calls", answer.Entries, len(wantTools))
	}
	for i, tool := range wantTools {
		if got := answer.Entries[i].Tool; got != tool {
			t.Errorf("entries[%d].tool is %q, want %q", i, got, tool)
		}
	}
	if first := answer.Entries[0]; first.ResultCount != 2 || !first.OK || first.Agent != "a-5950e4c3" {
		t.Errorf("the search call is %+v, want 2 results, ok, its agent", first)
	}
}

// TestInvocationActivityForAnUnreadableAgentIsEmpty holds review focus 3 on this route:
// an agent the caller was not granted answers as an empty list — and neither the log
// nor the transcript is read for it, so nothing they hold can leak through the shape
// of the answer.
func TestInvocationActivityForAnUnreadableAgentIsEmpty(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-hidden", InvocationID: "inv-1", Tool: "add_memory", OK: true, At: time.Now()})

	hubf := &hubapi.Fake{Invocations: map[string]string{"inv-1": "a-hidden"}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: a run of an agent you cannot read is empty, not an error", rec.Code)
	}

	var answer activityAnswer
	decode(t, rec, &answer)
	if answer.Entries == nil {
		t.Error("entries is null, want an empty list: the console maps over it")
	}
	if len(answer.Entries) != 0 {
		t.Errorf("entries are %+v, want none", answer.Entries)
	}
	// The one read made was the one the route cannot skip — whose run is this — and
	// no transcript was fetched for an answer that will be empty.
	if calledWith(hubf.Calls, "Conversation", callerToken) {
		t.Errorf("hub calls are %q, want no Conversation read", hubf.Calls)
	}
}

// TestInvocationActivityForARunTheHubRefusesIsEmpty holds the same promise as the unreadable
// agent's, on the path the real hub takes: GET /api/v1/invocations/{id} runs the visibility
// rule itself — `requireRead` on the run's agent — and answers a caller it cannot grant with
// 403, not with the agent. Handing that back would be a different status from the 404 "no
// such invocation", and the difference between the two says *this run exists and belongs to
// somebody you may not read*. It is answered as an invisible agent is answered here: the same
// empty body a readable run with nothing to show gets, with neither the log nor the
// transcript opened — the log holds a row of this run, and a refusal is not a licence to
// render it.
func TestInvocationActivityForARunTheHubRefusesIsEmpty(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-hidden", InvocationID: "inv-1", Tool: "add_memory", OK: true, At: time.Now()})

	hubf := &hubapi.Fake{HiddenInvocations: map[string]string{"inv-1": "a-hidden"}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: a run you may not read is empty, not an error (body %q)", rec.Code, rec.Body.String())
	}

	var answer activityAnswer
	decode(t, rec, &answer)
	if answer.Entries == nil {
		t.Error("entries is null, want an empty list: the console maps over it")
	}
	if len(answer.Entries) != 0 {
		t.Errorf("entries are %+v, want none", answer.Entries)
	}
	if calledWith(hubf.Calls, "Conversation", callerToken) {
		t.Errorf("hub calls are %q, want no Conversation read", hubf.Calls)
	}
}

// TestInvocationActivityFromThePluginsOwnRowsWhenTheHubHasNeverHeardOfIt is the path the
// design promises and the route did not take: "GET /api/invocations/{id}/activity reads its
// own activity log by invocation id". The plugin's rows are the record of calls made through
// it, and they outlive the hub's record of an agent that was retired — a run the hub cannot
// name is still a run the tools were called through. Answering 404 there threw away the one
// source that could answer, and the console's "what did this invocation do?" went blank over
// real rows. Rows whose agent the caller may not read stay unshown.
func TestInvocationActivityFromThePluginsOwnRowsWhenTheHubHasNeverHeardOfIt(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-visible", InvocationID: "inv-1", Tool: "search_memories", Text: "deploy", OK: true, At: time.Unix(1700000000, 0)})
	seed(t, log, activity.Entry{Agent: "a-hidden", InvocationID: "inv-1", Tool: "add_memory", OK: true, At: time.Unix(1700000001, 0)})

	// Nothing seeded: the hub has never heard of inv-1.
	h := newAPI(t, &hubapi.Fake{}, nil, log, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 — the plugin holds rows of this run (body %q)", rec.Code, rec.Body.String())
	}

	var answer activityAnswer
	decode(t, rec, &answer)
	if len(answer.Entries) != 1 || answer.Entries[0].Agent != "a-visible" {
		t.Errorf("entries are %+v, want the readable row and not the other agent's", answer.Entries)
	}
	if answer.Source != "plugin" {
		t.Errorf("source = %q, want plugin: these are the plugin's own rows", answer.Source)
	}
}

// TestInvocationActivityThePluginsRowsCannotShowIsStillMissing is the same fallback with
// nothing it may hand over. Rows of an agent the caller may not read are not this caller's to
// see, and a run whose readable rows are none keeps the 404 it gave before — the fallback is
// not a way to learn that an unreadable run has rows.
func TestInvocationActivityThePluginsRowsCannotShowIsStillMissing(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-hidden", InvocationID: "inv-1", Tool: "add_memory", OK: true, At: time.Unix(1700000001, 0)})

	h := newAPI(t, &hubapi.Fake{}, nil, log, visibility.AllowList{Agents: []string{"a-visible"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404: the log holds rows of the run and none of them are this caller's", rec.Code)
	}
}

// TestInvocationActivityHoldsARowsAgentToItself is what filtering the log by visibility is for
// on the path where the hub does know the run. The caller is granted the run's own agent, and a
// run that called another agent's tools left that agent's rows under the same id: being allowed
// the run is not being allowed every agent that took part in it, and the rows are the other
// agent's.
func TestInvocationActivityHoldsARowsAgentToItself(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-chat", InvocationID: "inv-1", Tool: "search_memories", OK: true, At: time.Unix(1700000000, 0)})
	seed(t, log, activity.Entry{Agent: "a-refiner", InvocationID: "inv-1", Tool: "add_memory", OK: true, At: time.Unix(1700000001, 0)})

	hubf := &hubapi.Fake{Invocations: map[string]string{"inv-1": "a-chat"}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-chat"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	var answer activityAnswer
	decode(t, rec, &answer)
	if len(answer.Entries) != 1 || answer.Entries[0].Agent != "a-chat" {
		t.Errorf("entries are %+v, want the readable agent's row and not the other one's", answer.Entries)
	}
}

// TestInvocationActivityWithoutACredentialIsRefused is the backend rule again: no
// caller behind the request, no answer — the plugin's own identity would see the run
// whoever asked for cannot.
func TestInvocationActivityWithoutACredentialIsRefused(t *testing.T) {
	hubf := &hubapi.Fake{Invocations: map[string]string{"inv-1": "a-refiner"}}
	h := newAPI(t, hubf, nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := getAs(t, h, "/api/invocations/inv-1/activity", "", callerContext)
	wantError(t, rec, http.StatusUnauthorized, "missing credential")
	if len(hubf.Calls) != 0 {
		t.Errorf("hub calls are %q, want none", hubf.Calls)
	}
}

// TestInvocationActivityForARunThatDoesNotExist distinguishes the hub's two refusals:
// a run nobody has is a 404, and a hub that would not answer at all is the 502 the
// console shows as a hub problem — an empty list would read as "that run made no
// memory calls", which is a different claim than "nobody answered".
func TestInvocationActivityForARunThatDoesNotExist(t *testing.T) {
	hubf := &hubapi.Fake{Invocations: map[string]string{"inv-1": "a-refiner"}}
	h := newAPI(t, hubf, nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/invocations/inv-nope/activity")
	wantError(t, rec, http.StatusNotFound, "no such invocation")
}

// TestInvocationActivityWhenTheHubRefuses is the same route with a hub that answers
// with a failure rather than an answer.
func TestInvocationActivityWhenTheHubRefuses(t *testing.T) {
	hubf := &hubapi.Fake{Err: &hub.StatusError{Code: http.StatusInternalServerError}}
	h := newAPI(t, hubf, nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/invocations/inv-1/activity")
	wantError(t, rec, http.StatusBadGateway, "hub unavailable")
}
