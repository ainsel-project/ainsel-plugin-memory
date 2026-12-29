// Package visibility answers the one question an operator's read has to answer before it
// reads: which agents may this caller see.
//
// The plugin does not decide that. It gets one credential, its own, minted for the plugin
// rather than for the person or agent that happened to ask — so the plugin, not the hub,
// is the last thing standing between a caller and a list of agents they were never
// granted. The answer comes from the hub, asked as the caller, through
// POST /api/v1/plugin-context/visible, and what comes back is exactly what the hub said.
package visibility

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// -- the fake hub ---------------------------------------------------------------------

// visibleCall is one request the Checker made to the hub: everything a test asks about it.
type visibleCall struct {
	bearer       string
	resourceType string
	names        []string
}

// fakeHub is what the real hub does with its group grants, expressed as "which of these
// names may this caller read" — the fixture AInsel publishes for the lookup, which the
// tests below are written against.
//
// It answers in the requested order, keeping only what the caller may read, and records
// every request so a test can assert on the call rather than only on the answer: the
// bearer the lookup went out with is the whole point of it.
type fakeHub struct {
	srv *httptest.Server

	readable map[string][]string

	mu    sync.Mutex
	calls []visibleCall

	status int
}

// newFakeHub starts the hub answering 200 until a case says otherwise.
func newFakeHub(t *testing.T, readable map[string][]string) *fakeHub {
	t.Helper()

	f := &fakeHub{readable: readable, status: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/plugin-context/visible" {
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}

		var req struct {
			ResourceType string   `json:"resourceType"`
			Names        []string `json:"names"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		f.mu.Lock()
		f.calls = append(f.calls, visibleCall{
			bearer:       bearer,
			resourceType: req.ResourceType,
			names:        req.Names,
		})
		status := f.status
		f.mu.Unlock()

		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		if req.ResourceType != "agent" {
			http.Error(w, "unknown resourceType", http.StatusBadRequest)
			return
		}

		visible := []string{}
		for _, name := range req.Names {
			if slices.Contains(f.readable[bearer], name) {
				visible = append(visible, name)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string][]string{"visible": visible})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// requests returns the requests the Checker made, oldest first.
func (f *fakeHub) requests() []visibleCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]visibleCall(nil), f.calls...)
}

// checker is the Checker for this hub, the one a plugin run with HUB_URL pointed at it
// would build.
func (f *fakeHub) checker() Checker {
	return NewChecker(hub.NewClient(f.srv.URL))
}

// operator is the caller an operator's read is made by: a user, resolved by the hub.
func operator() hub.Caller {
	return hub.Caller{PluginID: "memory", Kind: "user", Sub: "user:operator", Username: "operator"}
}

// asCaller stages a caller's credential on a context, the way the MCP endpoint stages the
// one that arrived on the request.
func asCaller(ctx context.Context, credential string) context.Context {
	return hub.WithCredential(ctx, credential)
}

// -- the copied fixture ---------------------------------------------------------------

// TestReadableAgents_OnlyAgentsTheCallerCanRead is AInsel's fixture, copied from
// services/hub/internal/plugintest/hello/visibility_test.go and renamed: it needs nothing
// from that package but the shape of the lookup, so it stands here next to the real
// Checker and runs against it.
//
// The rule it pins is the one AInsel's group model depends on. A plugin gets one
// credential, its own — minted for the plugin, not for the human or agent that happened to
// ask. So the plugin, not the hub, is the last thing standing between a caller and the list
// of agents it can see. The plugin cannot decide that list itself; it must ask the hub, as
// the caller, through POST /api/v1/plugin-context/visible, and then return exactly what the
// hub said.
//
// The fake hub below answers "visible = the names this caller may read", which is what the
// real hub does with its group grants. If this plugin ever returned an agent the hub did
// not list, this test would fail — and in production the caller would see an agent they
// were never granted.
func TestReadableAgents_OnlyAgentsTheCallerCanRead(t *testing.T) {
	// readable is the hub's group model, expressed as "which agents may this caller
	// read". a3 is readable by nobody, so a Checker that ignores the lookup is caught
	// by it.
	readable := map[string][]string{
		"ainselp_reader": {"a1"},
		"ainselp_admin":  {"a1", "a2"},
	}

	cases := []struct {
		name       string
		credential string
		want       []string
	}{
		{"reader sees only a1", "ainselp_reader", []string{"a1"}},
		{"admin sees a1 and a2", "ainselp_admin", []string{"a1", "a2"}},
		{"unknown caller sees nothing", "ainselp_stranger", []string{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHub(t, readable)

			got, err := h.checker().ReadableAgents(
				asCaller(context.Background(), tc.credential), operator(), []string{"a1", "a2", "a3"})
			if err != nil {
				t.Fatalf("ReadableAgents: %v", err)
			}
			if len(got) != len(tc.want) || !slices.Equal(got, tc.want) {
				t.Fatalf("visible: got %v, want %v", got, tc.want)
			}

			// The Checker must have asked the hub as this caller, not with its own
			// background credential: asking as itself would see every agent.
			calls := h.requests()
			if len(calls) != 1 {
				t.Fatalf("hub calls: got %d, want exactly 1", len(calls))
			}
			if calls[0].bearer != tc.credential {
				t.Errorf("hub was asked with %q, want exactly %q", calls[0].bearer, tc.credential)
			}
			if calls[0].resourceType != "agent" {
				t.Errorf("resourceType = %q, want %q", calls[0].resourceType, "agent")
			}

			// The copy-paste guard: nothing the hub did not list may come back.
			for _, name := range got {
				if !slices.Contains(readable[tc.credential], name) {
					t.Errorf("visible: got %q, which %s cannot read", name, tc.credential)
				}
			}
		})
	}
}

// -- the chunking ---------------------------------------------------------------------

// TestReadableAgentsChunksToWhatTheHubAccepts is the ceiling the hub puts on one lookup:
// more than 500 names in a request is refused, so a plugin that asked about every agent at
// once would fail on a hub with many agents — the install where this matters most.
//
// 600 candidates are therefore two calls of at most 500 names each, and the two answers
// come back merged: every readable name once, in the order they were asked about.
func TestReadableAgentsChunksToWhatTheHubAccepts(t *testing.T) {
	candidates := make([]string, 0, 600)
	readable := map[string][]string{"ainselp_all": {}}
	for i := range 600 {
		name := fmt.Sprintf("a-%03d", i)
		candidates = append(candidates, name)
		readable["ainselp_all"] = append(readable["ainselp_all"], name)
	}

	h := newFakeHub(t, readable)

	got, err := h.checker().ReadableAgents(
		asCaller(context.Background(), "ainselp_all"), operator(), candidates)
	if err != nil {
		t.Fatalf("ReadableAgents: %v", err)
	}

	calls := h.requests()
	if len(calls) != 2 {
		t.Fatalf("hub calls: got %d, want 2 (one per chunk)", len(calls))
	}
	for i, call := range calls {
		if len(call.names) == 0 || len(call.names) > 500 {
			t.Errorf("chunk %d holds %d names, want 1 to 500", i, len(call.names))
		}
		// Every chunk is asked as the caller, not only the first one.
		if call.bearer != "ainselp_all" {
			t.Errorf("chunk %d was asked with %q, want the caller's credential", i, call.bearer)
		}
	}
	if len(calls[0].names) != 500 || len(calls[1].names) != 100 {
		t.Errorf("chunk sizes: got %d and %d, want 500 and 100", len(calls[0].names), len(calls[1].names))
	}
	if !slices.Equal(got, candidates) {
		t.Errorf("merged answer = %d names, want all 600 in the order they were asked", len(got))
	}
}

// TestReadableAgentsWithNothingToAsk asks the hub nothing at all: an empty candidate list
// is an empty answer, not a lookup with an empty names array.
func TestReadableAgentsWithNothingToAsk(t *testing.T) {
	h := newFakeHub(t, map[string][]string{"ainselp_all": {"a1"}})

	got, err := h.checker().ReadableAgents(
		asCaller(context.Background(), "ainselp_all"), operator(), nil)
	if err != nil {
		t.Fatalf("ReadableAgents: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("visible = %v, want nothing", got)
	}
	if n := len(h.requests()); n != 0 {
		t.Errorf("hub calls: got %d, want none for nothing to ask", n)
	}
}

// TestReadableAgentsKeepsTheOrderItWasAskedIn and says each name once: the answer is read
// back as "which of what I asked about may I see", and a caller that asked twice gets one
// row, not two.
func TestReadableAgentsKeepsTheOrderItWasAskedIn(t *testing.T) {
	h := newFakeHub(t, map[string][]string{"ainselp_all": {"a1", "a2"}})

	got, err := h.checker().ReadableAgents(
		asCaller(context.Background(), "ainselp_all"), operator(), []string{"a2", "a1", "a2"})
	if err != nil {
		t.Fatalf("ReadableAgents: %v", err)
	}
	if want := []string{"a2", "a1"}; !slices.Equal(got, want) {
		t.Errorf("visible = %v, want %v (asked order, each once)", got, want)
	}
}

// -- failing closed -------------------------------------------------------------------

// TestReadableAgentsWithoutACredentialAsksNothing is the bug the fixture exists to catch,
// caught before it happens: a lookup made with no bearer is a lookup the hub answers 401 —
// and a plugin that fell back to its own identity here would be answering an operator's
// question with what the *plugin* may see, which is everything.
func TestReadableAgentsWithoutACredentialAsksNothing(t *testing.T) {
	h := newFakeHub(t, map[string][]string{"": {"a1"}})

	_, err := h.checker().ReadableAgents(context.Background(), operator(), []string{"a1"})
	if err == nil {
		t.Fatal("ReadableAgents answered without a credential, want a refusal")
	}
	if n := len(h.requests()); n != 0 {
		t.Errorf("hub calls: got %d, want none without a credential", n)
	}
}

// TestReadableAgentsWithoutACallerAsksNothing is the same rule read from the other side: no
// resolved caller means nobody behind the call, and a lookup for nobody is the plugin's own
// identity by another name.
func TestReadableAgentsWithoutACallerAsksNothing(t *testing.T) {
	h := newFakeHub(t, map[string][]string{"ainselp_all": {"a1"}})

	_, err := h.checker().ReadableAgents(
		asCaller(context.Background(), "ainselp_all"), hub.Caller{}, []string{"a1"})
	if err == nil {
		t.Fatal("ReadableAgents answered for no caller, want a refusal")
	}
	if n := len(h.requests()); n != 0 {
		t.Errorf("hub calls: got %d, want none for a call with no caller", n)
	}
}

// TestReadableAgentsPropagatesAHubFailure is the difference between "the hub says you may
// not see this" (an empty answer) and "the hub could not be asked" (an error). Flattening
// the second into the first would make a hub outage look like an empty plugin.
func TestReadableAgentsPropagatesAHubFailure(t *testing.T) {
	h := newFakeHub(t, map[string][]string{"ainselp_all": {"a1"}})
	h.status = http.StatusInternalServerError

	_, err := h.checker().ReadableAgents(
		asCaller(context.Background(), "ainselp_all"), operator(), []string{"a1"})
	if err == nil {
		t.Fatal("ReadableAgents answered with no error, want the hub's failure")
	}
	var se *hub.StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a *hub.StatusError", err)
	}
	if se.Code != http.StatusInternalServerError {
		t.Errorf("Code = %d, want %d", se.Code, http.StatusInternalServerError)
	}
}

// TestReadableAgentsWithoutAHub is a plugin run on its own, with no HUB_URL: there is no
// hub to ask, which is a refusal rather than an answer — the tool on the other end of this
// says so rather than reporting an agent nobody can see.
func TestReadableAgentsWithoutAHub(t *testing.T) {
	c := NewChecker(hub.NewClient(""))

	got, err := c.ReadableAgents(context.Background(), operator(), []string{"a1"})
	if err == nil {
		t.Fatalf("ReadableAgents = %v, %v; want a refusal with no hub to ask", got, err)
	}
}

// -- the allow list -------------------------------------------------------------------

// TestAllowListIsTheAnswerItself, and nothing else: it is the lookup for a test and for a
// plugin run on its own, so it asks nobody anything and answers about exactly the agents it
// was given.
func TestAllowListIsTheAnswerItself(t *testing.T) {
	tests := []struct {
		name       string
		allow      AllowList
		candidates []string
		want       []string
	}{
		{
			name:       "the readable one comes back",
			allow:      AllowList{Agents: []string{"a"}},
			candidates: []string{"a"},
			want:       []string{"a"},
		},
		{
			name:       "an agent off the list does not",
			allow:      AllowList{Agents: []string{"a"}},
			candidates: []string{"b"},
			want:       []string{},
		},
		{
			// The order the caller asked in, not the order the list was written in:
			// the answer is about what was asked.
			name:       "in the order it was asked",
			allow:      AllowList{Agents: []string{"a", "b"}},
			candidates: []string{"b", "c", "a"},
			want:       []string{"b", "a"},
		},
		{
			name:       "an empty list reads nothing",
			allow:      AllowList{},
			candidates: []string{"a"},
			want:       []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.allow.ReadableAgents(context.Background(), operator(), tt.candidates)
			if err != nil {
				t.Fatalf("ReadableAgents: %v", err)
			}
			if len(got) != len(tt.want) || !slices.Equal(got, tt.want) {
				t.Errorf("visible = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestAllowListNeedsNoCredential is what makes it usable as a stand-in: a check with no hub
// behind it answers from the list rather than refusing for want of a bearer.
func TestAllowListNeedsNoCredential(t *testing.T) {
	got, err := AllowList{Agents: []string{"a"}}.ReadableAgents(context.Background(), hub.Caller{}, []string{"a", "b"})
	if err != nil {
		t.Fatalf("ReadableAgents: %v", err)
	}
	if want := []string{"a"}; !slices.Equal(got, want) {
		t.Errorf("visible = %v, want %v", got, want)
	}
}
