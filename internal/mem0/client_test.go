package mem0

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// recordedRequest is what the stub mem0 server saw, so a test asserts on the call
// as it was sent — path, body, header — and not only on the answer that came back.
type recordedRequest struct {
	method string
	path   string
	raw    string
	auth   string
	ctype  string
	query  url.Values
	body   map[string]any
}

// mem0Stub answers every request with the given status and body, and records the
// one it answered. It returns the URL to point a Client at, so each test decides
// for itself which key (if any) to authenticate with.
func mem0Stub(t *testing.T, status int, body string) (string, *recordedRequest) {
	t.Helper()

	rec := &recordedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.raw = r.URL.EscapedPath()
		rec.auth = r.Header.Get("Authorization")
		rec.ctype = r.Header.Get("Content-Type")
		rec.query = r.URL.Query()
		_ = json.NewDecoder(r.Body).Decode(&rec.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	return srv.URL, rec
}

// TestNew checks the three things the constructor owes the caller: the fields are
// kept, a caller that brings no HTTP client gets one with the 10 s timeout, and
// every client — including a caller-supplied one — ends up with the call ceiling
// recorded, so the bound does not depend on which constructor path was taken. The
// injected client itself is kept as given, which is how a caller with its own
// transport (or a test that will not wait out 10 s) narrows the ceiling further.
func TestNew(t *testing.T) {
	c := New("http://mem0.ainsel.svc:8080", "k", nil)
	if c.BaseURL != "http://mem0.ainsel.svc:8080" {
		t.Errorf("BaseURL = %q, want %q", c.BaseURL, "http://mem0.ainsel.svc:8080")
	}
	if c.APIKey != "k" {
		t.Errorf("APIKey = %q, want %q", c.APIKey, "k")
	}
	if c.HTTP == nil {
		t.Fatal("HTTP is nil, want a client with the default timeout")
	}
	if want := 10 * time.Second; c.HTTP.Timeout != want {
		t.Errorf("HTTP.Timeout = %s, want %s", c.HTTP.Timeout, want)
	}
	if want := 10 * time.Second; c.callTimeout != want {
		t.Errorf("callTimeout = %s, want the %s ceiling", c.callTimeout, want)
	}

	custom := &http.Client{Timeout: time.Second}
	if got := New("http://x", "", custom); got.HTTP != custom {
		t.Error("New replaced an HTTP client it was handed")
	}
	// The hole this round is about: a client with no Timeout of its own. New keeps
	// it as given — the bound comes from the call ceiling, not from it.
	if got := New("http://x", "", &http.Client{}); got.callTimeout != 10*time.Second {
		t.Errorf("callTimeout for a timeout-less client = %s, want the ceiling", got.callTimeout)
	}
}

// TestCallTimeout pins how the ceiling is resolved, so a Client assembled without
// New — a struct literal in a test, a hand-built one in a later task — is bounded
// too: no override means the 10 s budget, a shorter one is respected, a looser one
// does not loosen the promise the tools make their callers.
func TestCallTimeout(t *testing.T) {
	tests := []struct {
		name string
		set  time.Duration
		want time.Duration
	}{
		{"no override (hand-built client)", 0, 10 * time.Second},
		{"tighter override", 50 * time.Millisecond, 50 * time.Millisecond},
		{"looser than the budget", time.Minute, 10 * time.Second},
		{"nonsense override", -time.Second, 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{BaseURL: "http://mem0.ainsel.svc:8080", HTTP: &http.Client{}}
			c.callTimeout = tt.set
			if got := c.timeout(); got != tt.want {
				t.Errorf("timeout() = %s, want %s", got, tt.want)
			}
		})
	}
}

// TestAdd pins the store call: POST /memories, the content as one user message,
// the caller's agent as user_id, the metadata alongside, the key as a bearer
// token — and the {"results":[…]} shape decoded into memories, with the
// timestamps parsed and the absent search score left nil.
func TestAdd(t *testing.T) {
	const created = "2026-10-22T10:00:00Z"
	u, rec := mem0Stub(t, http.StatusOK,
		`{"results":[{"id":"m1","memory":"The project uses Go 1.26.","user_id":"a-5950e4c3","metadata":{"kind":"fact"},"created_at":"`+created+`"}]}`)
	c := New(u, "secret-key", nil)

	got, err := c.Add(context.Background(), "a-5950e4c3", "The project uses Go 1.26.", map[string]any{"kind": "fact"})
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	if rec.method != http.MethodPost {
		t.Errorf("method = %s, want POST", rec.method)
	}
	if rec.path != "/memories" {
		t.Errorf("path = %q, want %q", rec.path, "/memories")
	}
	if rec.auth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", rec.auth, "Bearer secret-key")
	}
	if rec.ctype != "application/json" {
		t.Errorf("Content-Type = %q, want %q", rec.ctype, "application/json")
	}
	if rec.body["user_id"] != "a-5950e4c3" {
		t.Errorf("body user_id = %v, want %q", rec.body["user_id"], "a-5950e4c3")
	}
	msgs, ok := rec.body["messages"].([]any)
	if !ok || len(msgs) != 1 {
		t.Fatalf("body messages = %v, want one message", rec.body["messages"])
	}
	msg, ok := msgs[0].(map[string]any)
	if !ok || msg["role"] != "user" || msg["content"] != "The project uses Go 1.26." {
		t.Errorf("body messages[0] = %v, want {role: user, content: the content}", msgs[0])
	}
	md, ok := rec.body["metadata"].(map[string]any)
	if !ok || md["kind"] != "fact" {
		t.Errorf("body metadata = %v, want {kind: fact}", rec.body["metadata"])
	}

	if len(got) != 1 {
		t.Fatalf("Add returned %d memories, want 1", len(got))
	}
	m := got[0]
	if m.ID != "m1" || m.Memory != "The project uses Go 1.26." || m.UserID != "a-5950e4c3" {
		t.Errorf("decoded memory = %+v", m)
	}
	if m.Metadata["kind"] != "fact" {
		t.Errorf("decoded metadata = %v, want {kind: fact}", m.Metadata)
	}
	want := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	if m.CreatedAt == nil || !m.CreatedAt.Equal(want) {
		t.Errorf("CreatedAt = %v, want %s", m.CreatedAt, want)
	}
	if m.UpdatedAt != nil {
		t.Errorf("UpdatedAt = %v, want nil (server sent none)", m.UpdatedAt)
	}
	if m.Score != nil {
		t.Errorf("Score = %v, want nil (an added memory has no relevance score)", *m.Score)
	}
}

// TestSearch pins the semantic search call: POST /search with query, user_id and
// top_k — and the bare-array shape the self-hosted server answers with on some
// deployments, decoded with the relevance score the caller ranks by.
func TestSearch(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK,
		`[{"id":"s1","memory":"The project uses Go 1.26.","user_id":"a-5950e4c3","score":0.87}]`)
	c := New(u, "secret-key", nil)

	got, err := c.Search(context.Background(), "a-5950e4c3", "what Go version", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if rec.method != http.MethodPost {
		t.Errorf("method = %s, want POST", rec.method)
	}
	if rec.path != "/search" {
		t.Errorf("path = %q, want %q", rec.path, "/search")
	}
	if rec.auth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", rec.auth, "Bearer secret-key")
	}
	if rec.body["query"] != "what Go version" || rec.body["user_id"] != "a-5950e4c3" {
		t.Errorf("body = %v, want query and user_id as sent", rec.body)
	}
	if rec.body["top_k"] != float64(5) {
		t.Errorf("body top_k = %v, want 5", rec.body["top_k"])
	}

	if len(got) != 1 {
		t.Fatalf("Search returned %d memories, want 1", len(got))
	}
	if got[0].ID != "s1" {
		t.Errorf("decoded ID = %q, want %q", got[0].ID, "s1")
	}
	if got[0].Score == nil || *got[0].Score != 0.87 {
		t.Errorf("Score = %v, want 0.87", got[0].Score)
	}
}

// TestList pins the list call: GET /memories with user_id and limit in the query.
// The key is optional on a self-hosted mem0 — an empty one sends no header at all
// — and the wrapped answer shape decodes just as the bare array does.
func TestList(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK,
		`{"results":[{"id":"l1","memory":"first","user_id":"a-5950e4c3"},{"id":"l2","memory":"second","user_id":"a-5950e4c3"}]}`)
	c := New(u, "", nil)

	got, err := c.List(context.Background(), "a-5950e4c3", 5)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if rec.method != http.MethodGet {
		t.Errorf("method = %s, want GET", rec.method)
	}
	if rec.path != "/memories" {
		t.Errorf("path = %q, want %q", rec.path, "/memories")
	}
	if rec.auth != "" {
		t.Errorf("Authorization = %q, want no header when there is no key", rec.auth)
	}
	if rec.query.Get("user_id") != "a-5950e4c3" {
		t.Errorf("query user_id = %q, want %q", rec.query.Get("user_id"), "a-5950e4c3")
	}
	if rec.query.Get("limit") != "5" {
		t.Errorf("query limit = %q, want %q", rec.query.Get("limit"), "5")
	}
	if len(got) != 2 || got[0].ID != "l1" || got[1].ID != "l2" {
		t.Fatalf("List returned %+v, want the two stored memories", got)
	}
}

func TestMemoryCounts(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK, `[
		{"id":"a-1","type":"user","total_memories":3},
		{"id":"run-1","type":"run","total_memories":8},
		{"id":"a-2","type":"user","total_memories":0}
	]`)
	c := New(u, "secret-key", nil)

	got, err := c.MemoryCounts(context.Background())
	if err != nil {
		t.Fatalf("MemoryCounts: %v", err)
	}
	if len(got) != 2 || got["a-1"] != 3 || got["a-2"] != 0 {
		t.Errorf("counts = %+v, want only a-1: 3 and a-2: 0", got)
	}
	if _, ok := got["run-1"]; ok {
		t.Error("run entity included in user memory counts")
	}
	if rec.method != http.MethodGet || rec.path != "/entities" || len(rec.query) != 0 {
		t.Errorf("request = %s %s?%v, want GET /entities with no query", rec.method, rec.path, rec.query)
	}
	if rec.auth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want bearer key", rec.auth)
	}
}

func TestMemoryCountsRejectsShapeDrift(t *testing.T) {
	u, _ := mem0Stub(t, http.StatusOK, `{"results":[]}`)
	c := New(u, "", nil)

	if _, err := c.MemoryCounts(context.Background()); err == nil || !strings.Contains(err.Error(), "/entities") {
		t.Errorf("MemoryCounts error = %v, want an /entities response error", err)
	}
}

// TestListBareArray covers the other response shape on the same call, so both
// shapes the self-hosted server is known to answer with are pinned on more than
// one endpoint.
func TestListBareArray(t *testing.T) {
	u, _ := mem0Stub(t, http.StatusOK, `[{"id":"l1","memory":"first","user_id":"a-1"}]`)
	c := New(u, "", nil)

	got, err := c.List(context.Background(), "a-1", 50)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].ID != "l1" {
		t.Fatalf("List returned %+v, want the one stored memory", got)
	}
}

// TestAddNilMetadataOmitsIt checks that a call with no metadata sends none,
// rather than a null the server would have to tolerate.
func TestAddNilMetadataOmitsIt(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK, `[]`)
	c := New(u, "", nil)

	if _, err := c.Add(context.Background(), "a-1", "a fact", nil); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, ok := rec.body["metadata"]; ok {
		t.Errorf("body carries metadata %v, want the field absent for nil metadata", rec.body["metadata"])
	}
}

// TestStatusError checks that a mem0 answering with a failure arrives as an error
// naming the status — a 404 for an agent with nothing stored and a 500 both fail the
// tool call, but they are different answers from an unreachable server and the caller
// has to be able to tell them apart. The status body is not decoded: an error payload
// on a failure status stays a *StatusError, whatever shape it carries.
// A limit or a top_k that is not a count is not sent at all. limit=0 asks for a page of
// nothing and limit=-5 asks the server for a validation error, which comes back as an
// opaque "mem0 returned 422" — while the same call with the parameter absent gets the
// server's own default, which is what "the caller did not say" means.
func TestNonPositiveLimitsGoAbsent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"zero", 0},
		{"negative", -5},
	} {
		t.Run("List/"+tc.name, func(t *testing.T) {
			u, rec := mem0Stub(t, http.StatusOK, `[]`)
			if _, err := New(u, "", nil).List(context.Background(), "a-1", tc.limit); err != nil {
				t.Fatalf("List: %v", err)
			}
			if rec.query.Has("limit") {
				t.Errorf("query carries limit=%q, want the parameter absent", rec.query.Get("limit"))
			}
		})
		t.Run("Search/"+tc.name, func(t *testing.T) {
			u, rec := mem0Stub(t, http.StatusOK, `[]`)
			if _, err := New(u, "", nil).Search(context.Background(), "a-1", "q", tc.limit); err != nil {
				t.Fatalf("Search: %v", err)
			}
			if _, sent := rec.body["top_k"]; sent {
				t.Errorf("body carries top_k=%v, want the field absent", rec.body["top_k"])
			}
		})
	}
}

func TestStatusError(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		u, _ := mem0Stub(t, status, `{"detail":"not found"}`)
		c := New(u, "", nil)

		_, err := c.List(context.Background(), "a-1", 5)
		if err == nil {
			t.Fatalf("List against a %d: want an error", status)
		}
		var se *StatusError
		if !errors.As(err, &se) || se.Code != status {
			t.Errorf("error = %v (%T), want a *StatusError with Code %d", err, err, status)
		}
		if !strings.Contains(err.Error(), strconv.Itoa(status)) {
			t.Errorf("error text %q does not mention the status", err.Error())
		}
	}
}

// TestTimeout checks the shape of a slow mem0: a server that sleeps past the
// client's timeout comes back as an error, not as a call that hangs forever. The
// timeout is the injected 50 ms one so the test does not wait out the real 10 s.
// The error is pinned as the timeout rather than as any failure: a bad URL or a
// reset connection would otherwise satisfy this test without proving the ceiling
// fired — and it must not be a *StatusError, which is how "mem0 refused" is told
// apart from "mem0 was too slow to answer".
func TestTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "", &http.Client{Timeout: 50 * time.Millisecond})
	_, err := c.List(context.Background(), "a-1", 5)
	if err == nil {
		t.Fatal("List against a server that sleeps past the timeout: want an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want one wrapping context.DeadlineExceeded", err)
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v (%T), want a timeout, not a *StatusError", err, err)
	}
}

// TestTimeoutlessClientStillGivesUp is the ceiling as a guarantee rather than a
// convention: a caller that hands in a client with no Timeout at all — a shared
// transport client, a client built off http.DefaultTransport — must still get a
// mem0 call that gives up, because the deadline goes on the request inside the
// client. Without it, an agent tool call hangs past the budget it promised its
// caller and nothing in the plugin notices. The ceiling is shortened for the test
// so it does not wait out the real 10 s.
func TestTimeoutlessClientStillGivesUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
		}
	}))
	t.Cleanup(srv.Close)

	c := New(srv.URL, "", &http.Client{}) // deliberately no Timeout
	c.callTimeout = 50 * time.Millisecond

	started := time.Now()
	_, err := c.Add(context.Background(), "a-1", "a fact", nil)
	if err == nil {
		t.Fatal("Add against a slow server with a timeout-less client: want an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want one wrapping context.DeadlineExceeded", err)
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v (%T), want a timeout, not a *StatusError", err, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("call took %s, want it cut off at the ceiling", elapsed)
	}
}

// TestObjectWithoutResultsIsAnError pins the response-shape contract: an object is
// accepted only when it carries "results". A body whose shape drifted — a
// "memories" key, a paginated envelope, an error payload served on a 200 — must
// not decode to "no memories": that answer is indistinguishable, in the console
// and in the activity row, from an agent that genuinely has nothing stored. It is
// a decode error and not a *StatusError, because the status did say 200.
func TestObjectWithoutResultsIsAnError(t *testing.T) {
	bodies := []string{
		`{"detail":"not found"}`,
		`{"memories":[{"id":"m1","memory":"would be lost","user_id":"a-1"}]}`,
		`{"count":2,"next":null}`,
		`{"foo":"bar"}`,
		`{}`,
	}
	for _, body := range bodies {
		u, _ := mem0Stub(t, http.StatusOK, body)
		c := New(u, "", nil)

		got, err := c.List(context.Background(), "a-1", 5)
		if err == nil {
			t.Errorf("body %s: want an error, got %d memories", body, len(got))
			continue
		}
		if len(got) != 0 {
			t.Errorf("body %s: decoded %d memories alongside the error, want none", body, len(got))
		}
		var se *StatusError
		if errors.As(err, &se) {
			t.Errorf("body %s: error = %v, want a decode error, not a *StatusError", body, err)
		}
		// The failure has to say which call it came from: the path and the status.
		if !strings.Contains(err.Error(), "/memories") || !strings.Contains(err.Error(), "200") {
			t.Errorf("body %s: error %q does not name the path and the status", body, err)
		}
	}
}

// TestResponseBodies pins the rest of the decode boundary, mirroring the bad-body
// and unreachable pair in internal/hub: what counts as "nothing stored" and what
// counts as "mem0 answered something I cannot read". An empty body or an empty
// list is an empty answer; anything that is not the JSON list promised is an error
// — including one memory whose timestamp is not RFC 3339, which fails the whole
// list rather than passing a row with a silently missing timestamp.
func TestResponseBodies(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    int
		wantErr bool
	}{
		{"empty body", "", 0, false},
		{"whitespace body", "  \n\t ", 0, false},
		{"empty array", `[]`, 0, false},
		{"empty results", `{"results":[]}`, 0, false},
		{"null results", `{"results":null}`, 0, false},
		{"not json", `<html>not json</html>`, 0, true},
		{"bare string", `"just a string"`, 0, true},
		{"bare number", `42`, 0, true},
		{"truncated array", `[{"id":"m1"`, 0, true},
		{"truncated object", `{"results":`, 0, true},
		{"results is not a list", `{"results":"nope"}`, 0, true},
		{"memory is not an object", `{"results":["just a string"]}`, 0, true},
		{"timestamp is not RFC 3339", `{"results":[{"id":"m1","created_at":"last tuesday"}]}`, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, _ := mem0Stub(t, http.StatusOK, tt.body)
			c := New(u, "", nil)

			got, err := c.List(context.Background(), "a-1", 5)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want an error, got %d memories", len(got))
				}
				var se *StatusError
				if errors.As(err, &se) {
					t.Errorf("error = %v, want a decode error, not a *StatusError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if len(got) != tt.want {
				t.Errorf("decoded %d memories, want %d", len(got), tt.want)
			}
		})
	}
}

// TestAddAcceptsCreated pins the 2xx band on the call mem0 actually creates with:
// a server answering 201 with the memories it made is a success, not a failure.
func TestAddAcceptsCreated(t *testing.T) {
	u, _ := mem0Stub(t, http.StatusCreated, `[{"id":"m1","memory":"made","user_id":"a-1"}]`)
	c := New(u, "", nil)

	got, err := c.Add(context.Background(), "a-1", "a fact", nil)
	if err != nil {
		t.Fatalf("Add against a 201: %v", err)
	}
	if len(got) != 1 || got[0].ID != "m1" {
		t.Errorf("Add returned %+v, want the one created memory", got)
	}
}

// TestNoContentIsAnEmptyList covers the other edge of the 2xx band: a server that
// answers 204 with no body is saying "nothing", not "something went wrong".
func TestNoContentIsAnEmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, "", nil)

	got, err := c.List(context.Background(), "a-1", 5)
	if err != nil {
		t.Fatalf("List against a 204: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("List returned %d memories, want none", len(got))
	}
}

// TestResponseOverCapIsAnError pins the read cap: an answer bigger than the cap
// fails rather than arriving in full. The ceiling bounds how long a call may take;
// this bounds what a call can put in memory, which is the half the deadline does not
// cover — a fast server streaming a huge body is well inside 10 s.
func TestResponseOverCapIsAnError(t *testing.T) {
	u, _ := mem0Stub(t, http.StatusOK, strings.Repeat("x", maxResponseBytes+1))
	c := New(u, "", nil)

	_, err := c.List(context.Background(), "a-1", 5)
	if err == nil {
		t.Fatal("List against an oversized response: want an error")
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v, want a response-size error, not a *StatusError", err)
	}
}

// TestUnreachableIsNotAStatusError pins the other half of the distinction the
// package comment promises: a mem0 that is not there at all — scaled to zero, the
// Service name wrong — is a transport error rather than a *StatusError, so
// "mem0 unreachable" and "mem0 refused" stay tellable apart by error type. It also
// pins that the failure text carries no key material.
func TestUnreachableIsNotAStatusError(t *testing.T) {
	c := New("http://127.0.0.1:1", "secret-key", nil)

	_, err := c.Search(context.Background(), "a-1", "q", 5)
	if err == nil {
		t.Fatal("Search against an unreachable mem0: want an error")
	}
	var se *StatusError
	if errors.As(err, &se) {
		t.Errorf("error = %v (%T), want a transport error", err, err)
	}
	if strings.Contains(err.Error(), "secret-key") {
		t.Errorf("error %q leaks the key", err)
	}
}

// TestGetReturnsOneMemory pins the single-memory read: GET /memories/{id} with the
// key as a bearer token, and one memory object decoded — not a list — with its
// timestamps parsed.
func TestGetReturnsOneMemory(t *testing.T) {
	const created = "2026-10-22T10:00:00Z"
	u, rec := mem0Stub(t, http.StatusOK,
		`{"id":"m-1","memory":"The project uses Go 1.26.","user_id":"a-1","metadata":{"kind":"fact"},"created_at":"`+created+`"}`)
	c := New(u, "secret-key", nil)

	got, err := c.Get(context.Background(), "m-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if rec.method != http.MethodGet {
		t.Errorf("method = %s, want GET", rec.method)
	}
	if rec.path != "/memories/m-1" {
		t.Errorf("path = %q, want %q", rec.path, "/memories/m-1")
	}
	if rec.auth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", rec.auth, "Bearer secret-key")
	}
	if got.ID != "m-1" || got.Memory != "The project uses Go 1.26." || got.UserID != "a-1" {
		t.Errorf("Get returned %+v", got)
	}
	if got.Metadata["kind"] != "fact" {
		t.Errorf("metadata = %v, want {kind: fact}", got.Metadata)
	}
	want := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
	if got.CreatedAt == nil || !got.CreatedAt.Equal(want) {
		t.Errorf("CreatedAt = %v, want %s", got.CreatedAt, want)
	}
}

// TestGet404IsStatusError checks that an unknown memory arrives as a *StatusError
// carrying 404, so the caller can tell "no such memory" from an unreachable mem0.
func TestGet404IsStatusError(t *testing.T) {
	u, _ := mem0Stub(t, http.StatusNotFound, `{"detail":"Memory not found"}`)
	c := New(u, "", nil)

	_, err := c.Get(context.Background(), "gone")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusNotFound {
		t.Errorf("error = %v (%T), want a *StatusError with Code 404", err, err)
	}
}

// TestUpdateSendsTextAndReturnsMemory pins the rewrite call: PUT /memories/{id} with
// the new text as {"text": ...}, and the updated memory object decoded from the answer.
func TestUpdateSendsTextAndReturnsMemory(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK,
		`{"id":"m-1","memory":"new","user_id":"a-1"}`)
	c := New(u, "secret-key", nil)

	got, err := c.Update(context.Background(), "m-1", "new")
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	if rec.method != http.MethodPut {
		t.Errorf("method = %s, want PUT", rec.method)
	}
	if rec.path != "/memories/m-1" {
		t.Errorf("path = %q, want %q", rec.path, "/memories/m-1")
	}
	if rec.ctype != "application/json" {
		t.Errorf("Content-Type = %q, want %q", rec.ctype, "application/json")
	}
	if len(rec.body) != 1 || rec.body["text"] != "new" {
		t.Errorf("body = %v, want exactly {text: new}", rec.body)
	}
	if got.ID != "m-1" || got.Memory != "new" {
		t.Errorf("Update returned %+v, want the updated memory", got)
	}
}

// TestDeleteSendsDelete pins the forget call: DELETE /memories/{id} with the key, and
// no error on mem0's {"message": ...} answer.
func TestDeleteSendsDelete(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK, `{"message":"Memory deleted"}`)
	c := New(u, "secret-key", nil)

	if err := c.Delete(context.Background(), "m-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if rec.method != http.MethodDelete {
		t.Errorf("method = %s, want DELETE", rec.method)
	}
	if rec.path != "/memories/m-1" {
		t.Errorf("path = %q, want %q", rec.path, "/memories/m-1")
	}
	if rec.auth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want %q", rec.auth, "Bearer secret-key")
	}
}

// TestIDIsPathEscaped checks that an id holding a slash is one path segment on the
// wire, not two: a/b travels as a%2Fb, so it cannot address another memory's route.
func TestIDIsPathEscaped(t *testing.T) {
	u, rec := mem0Stub(t, http.StatusOK, `{"id":"a/b","memory":"x","user_id":"a-1"}`)
	c := New(u, "", nil)

	if _, err := c.Get(context.Background(), "a/b"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if rec.raw != "/memories/a%2Fb" {
		t.Errorf("escaped path = %q, want %q", rec.raw, "/memories/a%2Fb")
	}
}

// TestInvalidIDIsRejectedBeforeAnyRequest pins the id guard on the three single-memory
// calls. An id from an LLM tool argument that is empty or a dot segment would otherwise
// be cleaned by path.Join into a different route (Delete("..") targets "/", "" targets
// the bulk /memories route), so the call fails with ErrInvalidID and the server sees
// no request at all.
func TestInvalidIDIsRejectedBeforeAnyRequest(t *testing.T) {
	for _, id := range []string{"", ".", ".."} {
		calls := map[string]func(c *Client) error{
			"Get": func(c *Client) error {
				_, err := c.Get(context.Background(), id)
				return err
			},
			"Update": func(c *Client) error {
				_, err := c.Update(context.Background(), id, "new")
				return err
			},
			"Delete": func(c *Client) error {
				return c.Delete(context.Background(), id)
			},
		}
		for name, call := range calls {
			t.Run(name+"/"+strconv.Quote(id), func(t *testing.T) {
				u, rec := mem0Stub(t, http.StatusOK, `{"message":"Memory deleted"}`)
				err := call(New(u, "", nil))
				if !errors.Is(err, ErrInvalidID) {
					t.Errorf("error = %v, want ErrInvalidID", err)
				}
				if rec.method != "" {
					t.Errorf("server saw %s %s, want no request", rec.method, rec.path)
				}
			})
		}
	}
}
