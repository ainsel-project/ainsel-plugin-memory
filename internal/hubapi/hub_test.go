package hubapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// fakeHub is a hub whose answers a test writes down, and the record of what it was
// asked for: the path, the query and the bearer on every call. The console's reads are
// made as the caller who asked, so "which credential went out" is the thing a test has
// to be able to see, and a hub that answered without one would be answering with the
// plugin's own identity — which sees every agent.
type fakeHub struct {
	// handler answers one request.
	handler func(w http.ResponseWriter, r *http.Request)

	// got is what arrived, one line per call. The handler runs on the server's
	// goroutine, so it is written and read under a lock.
	got []string
	mu  sync.Mutex
}

func (f *fakeHub) record(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, line)
}

// calls is the record read back, once the request has returned.
func (f *fakeHub) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.got...)
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r.Method + " " + r.URL.RequestURI() + " bearer=" + r.Header.Get("Authorization"))
	f.handler(w, r)
}

// newHub starts a hub that answers with handler, and returns the client for it.
func newHub(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*client, *fakeHub) {
	t.Helper()

	fake := &fakeHub{handler: handler}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	c := New(srv.URL)
	cl, ok := c.(*client)
	if !ok {
		t.Fatalf("New over a hub URL gave %T, want *client", c)
	}
	return cl, fake
}

func writeJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("cannot write the fixture: %v", err)
	}
}

// TestListAgents reads the agent list, and checks the two things that make the read the
// caller's own rather than the plugin's: the path the hub's route table knows, and the
// bearer that came with the request.
func TestListAgents(t *testing.T) {
	var page int
	c, fake := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents" {
			t.Errorf("path = %q, want /api/v1/agents", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer caller-token" {
			t.Errorf("bearer = %q, want the caller's credential", got)
		}
		if got := r.URL.Query().Get("pageSize"); got != "200" {
			t.Errorf("pageSize = %q, want the hub's largest page", got)
		}
		page++
		if page == 1 {
			writeJSON(t, w, map[string]any{
				"items": []map[string]any{{"id": "a-1", "name": "Refiner"}, {"id": "a-2", "name": "Ops"}},
				"total": 3,
			})
			return
		}
		writeJSON(t, w, map[string]any{
			"items": []map[string]any{{"id": "a-3", "name": "Ops"}},
			"total": 3,
		})
	})

	agents, err := c.ListAgents(context.Background(), "caller-token")
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	// Both names of each agent, in the hub's order. The id is what memory is filed under
	// (ruling C3); the name is what the console shows the agent by.
	want := []Agent{{ID: "a-1", Name: "Refiner"}, {ID: "a-2", Name: "Ops"}, {ID: "a-3", Name: "Ops"}}
	if len(agents) != len(want) {
		t.Fatalf("agents = %v, want %d agents", agents, len(want))
	}
	for i, a := range agents {
		if a.ID != want[i].ID || a.Name != want[i].Name {
			t.Errorf("agent %d = %q/%q, want %q/%q", i, a.ID, a.Name, want[i].ID, want[i].Name)
		}
	}
	if got := fake.calls(); len(got) != 2 {
		t.Errorf("hub calls = %v, want two pages", got)
	}
}

// TestListAgentsStopsWhenTheHubAnswersNothing guards the loop that walks pages: a hub
// that never reports a full total must still stop, and the answer stays what was read.
func TestListAgentsStopsWhenTheHubAnswersNothing(t *testing.T) {
	var calls int
	c, _ := newHub(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(t, w, map[string]any{"items": []map[string]any{}, "total": 99})
	})

	got, err := c.ListAgents(context.Background(), "caller-token")
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("agents = %v, want none", got)
	}
	if calls != 1 {
		t.Errorf("hub calls = %d, want one: an empty page is the end of the list", calls)
	}
}

// TestInvocation reads the one fact the invocation view needs: whose run this was.
func TestInvocation(t *testing.T) {
	c, fake := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/invocations/inv-8f2a41c7" {
			t.Errorf("path = %q, want the invocation's own path", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"id":        "inv-8f2a41c7",
			"agentName": "a-5950e4c3",
			"status":    "success",
		})
	})

	agent, err := c.Invocation(context.Background(), "caller-token", "inv-8f2a41c7")
	if err != nil {
		t.Fatalf("Invocation: %v", err)
	}
	if agent != "a-5950e4c3" {
		t.Errorf("agent = %q, want the invocation's agent id", agent)
	}
	if got := fake.calls(); len(got) != 1 || !strings.HasPrefix(got[0], "GET /api/v1/invocations/inv-8f2a41c7") {
		t.Errorf("hub calls = %v, want the invocation read", got)
	}
}

// TestInvocationWithoutAnID never reaches the hub: an unfiltered invocation read is a
// question about every run, and nobody asking for one of them asked for that.
func TestInvocationWithoutAnID(t *testing.T) {
	c, fake := newHub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the hub was called for an invocation read with no id")
	})

	if _, err := c.Invocation(context.Background(), "caller-token", ""); err == nil {
		t.Fatal("Invocation with no id succeeded, want a refusal")
	}
	if got := fake.calls(); len(got) != 0 {
		t.Errorf("hub calls = %v, want none", got)
	}
}

// TestConversation keeps the hub's answer as the bytes it arrived in: the transcript
// reader takes the response body as written, so nothing here re-encodes it.
func TestConversation(t *testing.T) {
	const body = `{"messages":[{"invocationId":"inv-1","role":"assistant"}],"total":1}`
	c, fake := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/observability/conversations" {
			t.Errorf("path = %q, want the conversations route", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("invocation") != "inv-1" {
			t.Errorf("invocation = %q, want the run that was asked for", q.Get("invocation"))
		}
		// The hub's own ceiling: a run's messages are read in one go, and the hub's
		// default page of 100 would silently cut a long run short.
		if q.Get("limit") != "500" {
			t.Errorf("limit = %q, want 500", q.Get("limit"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})

	got, err := c.Conversation(context.Background(), "caller-token", "inv-1")
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	if string(got) != body {
		t.Errorf("body = %s, want the hub's bytes unchanged", got)
	}
	if calls := fake.calls(); len(calls) != 1 {
		t.Errorf("hub calls = %v, want one", calls)
	}
}

// TestConversationWithoutAnID: the same guard as the invocation read. Reading
// conversations with no filter is the hub's whole telemetry scope for this caller — not
// what a view of one run asked for.
func TestConversationWithoutAnID(t *testing.T) {
	c, fake := newHub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the hub was called for a conversation with no invocation id")
	})

	if _, err := c.Conversation(context.Background(), "caller-token", ""); err == nil {
		t.Fatal("Conversation with no id succeeded, want a refusal")
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Errorf("hub calls = %v, want none", calls)
	}
}

// TestAgentsForPersona filters the agent list by persona. There is no persona→agents
// route to call (see AgentsForPersona), so the one list this plugin is allowed to read
// is read and filtered here.
func TestAgentsForPersona(t *testing.T) {
	c, _ := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents" {
			t.Errorf("path = %q, want the agent list", r.URL.Path)
		}
		writeJSON(t, w, map[string]any{
			"items": []map[string]any{
				{"id": "a-1", "name": "ops-bot", "persona": map[string]string{"id": "p-7"}},
				{"id": "a-2", "name": "docs-bot", "persona": map[string]string{"id": "p-8"}},
				{"id": "a-3", "name": "night-bot", "persona": map[string]string{"id": "p-7"}},
				// An agent with no persona is an agent nobody's persona is used by.
				{"id": "a-4", "name": "bare-bot"},
			},
			"total": 4,
		})
	})

	got, err := c.AgentsForPersona(context.Background(), "caller-token", "p-7")
	if err != nil {
		t.Fatalf("AgentsForPersona: %v", err)
	}
	if len(got) != 2 || got[0].ID != "a-1" || got[1].ID != "a-3" {
		t.Errorf("agents = %v, want the two that use persona p-7", got)
	}
	// The display names travel with the ids, so the persona panel can label its rows.
	if len(got) == 2 && (got[0].Name != "ops-bot" || got[1].Name != "night-bot") {
		t.Errorf("agent names = %q, %q, want ops-bot, night-bot", got[0].Name, got[1].Name)
	}
}

// TestAgentsForPersonaWithoutAnID: filtering on an empty persona id would name every
// agent, which is not an answer about a persona.
func TestAgentsForPersonaWithoutAnID(t *testing.T) {
	c, fake := newHub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the hub was called for a persona read with no id")
	})

	if _, err := c.AgentsForPersona(context.Background(), "caller-token", ""); err == nil {
		t.Fatal("AgentsForPersona with no id succeeded, want a refusal")
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Errorf("hub calls = %v, want none", calls)
	}
}

// TestStatusErrorArrivesAsIs: "this caller may not see it" and "the hub did not answer"
// are different answers, and the API above maps them to different replies.
func TestStatusErrorArrivesAsIs(t *testing.T) {
	c, _ := newHub(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	})

	_, err := c.ListAgents(context.Background(), "caller-token")
	var status *hub.StatusError
	if !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatalf("ListAgents error = %v, want a hub StatusError with 403", err)
	}
}

// TestNewWithoutHub: HUB_URL unset is a plugin with nobody to ask. New hands back no
// Hub at all, which is how the API above learns to say it cannot answer rather than
// answering from a guess.
func TestNewWithoutHub(t *testing.T) {
	if got := New(""); got != nil {
		t.Errorf("New(\"\") = %#v, want no hub", got)
	}
}

// TestFakeAnswersLikeTheClient holds the fake to the shape the real client has: a test
// that reads a fixture off the fake is only worth anything if the fake answers the way
// the hub does.
func TestFakeAnswersLikeTheClient(t *testing.T) {
	f := &Fake{
		Agents:        []Agent{{ID: "a-1", Name: "Refiner", PersonaID: "p-1"}, {ID: "a-2", Name: "Ops", PersonaID: "p-2"}},
		Invocations:   map[string]string{"inv-1": "a-1"},
		Conversations: map[string][]byte{"inv-1": []byte(`{"messages":[],"total":0}`)},
	}

	agents, err := f.ListAgents(context.Background(), "caller-token")
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	// The ids and the names, as the real client hands them over.
	if len(agents) != 2 || agents[0].ID != "a-1" || agents[0].Name != "Refiner" || agents[1].ID != "a-2" {
		t.Errorf("agents = %v, want both seeded agents with their ids and names", agents)
	}
	persona, err := f.AgentsForPersona(context.Background(), "caller-token", "p-2")
	if err != nil {
		t.Fatalf("AgentsForPersona: %v", err)
	}
	if len(persona) != 1 || persona[0].ID != "a-2" || persona[0].Name != "Ops" {
		t.Errorf("persona agents = %v, want a-2 named Ops", persona)
	}
	agent, err := f.Invocation(context.Background(), "caller-token", "inv-1")
	if err != nil {
		t.Fatalf("Invocation: %v", err)
	}
	if agent != "a-1" {
		t.Errorf("agent = %q, want a-1", agent)
	}
	body, err := f.Conversation(context.Background(), "caller-token", "inv-1")
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	if string(body) != `{"messages":[],"total":0}` {
		t.Errorf("conversation = %s, want the seeded body", body)
	}
	if len(f.Calls) != 4 {
		t.Errorf("calls = %v, want all four recorded", f.Calls)
	}
}

// TestFakeRecordsTheCredentialItWasGiven: the API hands each read the credential that
// arrived with the request, and a fake that forgot to record it would let a route that
// dropped it pass.
func TestFakeRecordsTheCredentialItWasGiven(t *testing.T) {
	f := &Fake{}
	if _, err := f.ListAgents(context.Background(), "caller-token"); err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(f.Calls) != 1 || !strings.Contains(f.Calls[0], "caller-token") {
		t.Errorf("calls = %v, want the read recorded with the credential it was given", f.Calls)
	}
}

// TestFakeRefusesWithoutACredential: an empty credential is no identity to ask with, and
// the fake says so rather than answering as the plugin.
func TestFakeRefusesWithoutACredential(t *testing.T) {
	f := &Fake{Agents: []Agent{{ID: "a-1"}}}
	if _, err := f.ListAgents(context.Background(), ""); err == nil {
		t.Fatal("ListAgents with no credential succeeded, want a refusal")
	}
}

// TestFakeRefusesAHiddenInvocation is the caller-aware half of the fake: a run this caller
// may not read comes back as the hub returns it — a *hub.StatusError of 403 that names
// nothing — which is the answer a route above has to be tested against and could not be
// expressed while the fake answered only from a caller-blind map.
func TestFakeRefusesAHiddenInvocation(t *testing.T) {
	f := &Fake{HiddenInvocations: map[string]string{"inv-1": "a-hidden"}}

	var status *hub.StatusError
	if _, err := f.Invocation(context.Background(), "caller-token", "inv-1"); !errors.As(err, &status) || status.Code != http.StatusForbidden {
		t.Fatalf("Invocation of a hidden run = %v, want a hub StatusError with 403", err)
	}

	// A run nobody has is still the other refusal, so the two answers the route maps to
	// different replies stay distinguishable.
	if _, err := f.Invocation(context.Background(), "caller-token", "inv-nope"); !errors.As(err, &status) || status.Code != http.StatusNotFound {
		t.Errorf("Invocation of an unknown run = %v, want a hub StatusError with 404", err)
	}
}

// TestRefusesWithoutACredential holds the real client to the same rule the fake follows:
// the hub's routes answer a call with no bearer, and a read that sent none would be
// nobody's.
func TestRefusesWithoutACredential(t *testing.T) {
	c, fake := newHub(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the hub was called with no credential")
	})

	if _, err := c.ListAgents(context.Background(), ""); err == nil {
		t.Fatal("ListAgents with no credential succeeded, want a refusal")
	}
	if calls := fake.calls(); len(calls) != 0 {
		t.Errorf("hub calls = %v, want none", calls)
	}
}

// TestQueryEscaping: an id that needs escaping arrives as one segment, not as a path
// aimed somewhere else.
func TestQueryEscaping(t *testing.T) {
	var asked url.URL
	c, _ := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		asked = *r.URL
		writeJSON(t, w, map[string]any{"id": "x", "agentName": "a-1"})
	})

	if _, err := c.Invocation(context.Background(), "caller-token", "inv/../admin"); err != nil {
		t.Fatalf("Invocation: %v", err)
	}
	if strings.Contains(asked.EscapedPath(), "/admin") {
		t.Errorf("escaped path = %q, want the id kept as one segment", asked.EscapedPath())
	}
}

// TestPersonaOfReadsTheAgentThenItsPersona pins the two hops and the field names: the
// agent names its persona, and the persona route answers name and text.
func TestPersonaOfReadsTheAgentThenItsPersona(t *testing.T) {
	c, fake := newHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/a-1":
			_, _ = w.Write([]byte(`{"id":"a-1","persona":{"id":"p-1"}}`))
		case "/api/v1/agents/a-bare":
			_, _ = w.Write([]byte(`{"id":"a-bare"}`))
		case "/api/v1/personas/p-1":
			_, _ = w.Write([]byte(`{"id":"p-1","name":"Refiner","text":"Be terse."}`))
		default:
			http.NotFound(w, r)
		}
	})

	name, text, err := c.PersonaOf(context.Background(), "tok", "a-1")
	if err != nil || name != "Refiner" || text != "Be terse." {
		t.Fatalf("PersonaOf = %q, %q, %v; want Refiner, Be terse., nil", name, text, err)
	}
	if got := len(fake.calls()); got != 2 {
		t.Errorf("hub saw %d calls, want 2: %v", got, fake.calls())
	}

	name, text, err = c.PersonaOf(context.Background(), "tok", "a-bare")
	if err != nil || name != "" || text != "" {
		t.Errorf("agent without a persona = %q, %q, %v; want empty and no error", name, text, err)
	}
	if _, _, err := c.PersonaOf(context.Background(), "", "a-1"); err == nil {
		t.Error("PersonaOf without a credential succeeded")
	}
}
