package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// -- the answers, as the console reads them -----------------------------------------

// personaSummaryAnswer is one row per agent that uses the persona — the same row shape the
// overview table draws, so the panel and the table show an agent the same way.
type personaSummaryAnswer struct {
	Persona string `json:"persona"`
	Agents  []struct {
		Agent    string     `json:"agent"`
		Name     string     `json:"name"`
		Searches int        `json:"searches"`
		Stores   int        `json:"stores"`
		Lists    int        `json:"lists"`
		LastUsed *time.Time `json:"lastUsed"`
	} `json:"agents"`
}

// -- the persona summary ------------------------------------------------------------

// TestPersonaSummaryRowsPerAgentUsingThePersona is the persona panel: one row per agent that
// uses it, in the hub's order, with the counts from the log — including the agent with
// nothing to count, which is listed anyway because the panel is about who uses the persona.
func TestPersonaSummaryRowsPerAgentUsingThePersona(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-time.Hour)})
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "search_memories", OK: true, At: time.Now().Add(-time.Minute)})
	seed(t, log, activity.Entry{Agent: "a-writer", Tool: "add_memory", OK: true, At: time.Now().Add(-time.Minute)})

	hubf := &hubapi.Fake{Agents: []hubapi.Agent{
		{ID: "a-refiner", Name: "Refiner", PersonaID: "p-eng"},
		{ID: "a-writer", PersonaID: "p-eng"},
		{ID: "a-hidden", PersonaID: "p-eng"},
		{ID: "a-designer", PersonaID: "p-design"},
	}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-refiner", "a-writer"}})

	rec := get(t, h, "/api/personas/p-eng/summary")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer personaSummaryAnswer
	decode(t, rec, &answer)
	if answer.Persona != "p-eng" {
		t.Errorf("persona is %q, want p-eng", answer.Persona)
	}
	// The two readable users of the persona; a-hidden is not this caller's to read and
	// a-designer uses a different persona. Both are dropped from the answer rather than
	// named as empty rows, so nothing about them is reported.
	if len(answer.Agents) != 2 {
		t.Fatalf("agents are %+v, want the two readable users", answer.Agents)
	}
	if got := answer.Agents[0]; got.Agent != "a-refiner" || got.Searches != 2 || got.LastUsed == nil {
		t.Errorf("agents[0] is %+v, want a-refiner with its two searches", got)
	}
	if got := answer.Agents[1]; got.Agent != "a-writer" || got.Stores != 1 {
		t.Errorf("agents[1] is %+v, want a-writer with its one store", got)
	}
	// The panel labels its rows like the picker does: the display name where the hub has
	// one, nothing where it has none.
	if answer.Agents[0].Name != "Refiner" || answer.Agents[1].Name != "" {
		t.Errorf("names are %q, %q, want Refiner and empty", answer.Agents[0].Name, answer.Agents[1].Name)
	}
	if !calledWith(hubf.Calls, "AgentsForPersona", callerToken) {
		t.Errorf("hub calls are %q, want AgentsForPersona with the caller's credential", hubf.Calls)
	}
}

// TestPersonaSummaryWithNoAgentsUnderItIsEmpty covers what the contract cannot answer: there
// is no persona→agents route, so the panel cannot tell "this persona has no agents" from
// "there is no such persona" — and both are answered as the empty list rather than as an
// error that would claim to know which it is.
func TestPersonaSummaryWithNoAgentsUnderItIsEmpty(t *testing.T) {
	log := openLog(t)
	seed(t, log, activity.Entry{Agent: "a-refiner", Tool: "add_memory", OK: true, At: time.Now()})

	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-refiner", PersonaID: "p-eng"}}}
	h := newAPI(t, hubf, nil, log, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := get(t, h, "/api/personas/p-nope/summary")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	var answer personaSummaryAnswer
	decode(t, rec, &answer)
	if answer.Agents == nil {
		t.Error("agents is null, want an empty list: the console maps over it")
	}
	if len(answer.Agents) != 0 {
		t.Errorf("agents are %+v, want none", answer.Agents)
	}
}

// TestPersonaSummaryWithoutACredentialIsRefused: no caller, no answer — and the hub is never
// asked, which is the point of refusing before the first read.
func TestPersonaSummaryWithoutACredentialIsRefused(t *testing.T) {
	hubf := &hubapi.Fake{Agents: []hubapi.Agent{{ID: "a-refiner", PersonaID: "p-eng"}}}
	h := newAPI(t, hubf, nil, nil, visibility.AllowList{Agents: []string{"a-refiner"}})

	rec := getAs(t, h, "/api/personas/p-eng/summary", "", callerContext)
	wantError(t, rec, http.StatusUnauthorized, "missing credential")
	if len(hubf.Calls) != 0 {
		t.Errorf("hub calls are %q, want none", hubf.Calls)
	}
}
