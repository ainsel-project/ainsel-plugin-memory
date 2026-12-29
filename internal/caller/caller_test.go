package caller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// fakeHub is the hub's GET /api/v1/plugin-context as a resolver sees it: what it
// answers, with which credential it was asked, and how often it was asked at all.
// The count is the point of most of these tests — a resolver that asks the hub
// again on a request it could have answered itself is a resolver that has to be
// reachable for every call.
type fakeHub struct {
	t *testing.T

	mu     sync.Mutex
	calls  int
	auth   []string
	caller hub.Caller
	status int
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Method != http.MethodGet {
		f.t.Errorf("%s %s: the hub's context is read with GET", r.Method, r.URL.Path)
	}
	if r.URL.Path != "/api/v1/plugin-context" {
		f.t.Errorf("path = %q, want /api/v1/plugin-context", r.URL.Path)
	}
	f.calls++
	f.auth = append(f.auth, r.Header.Get("Authorization"))

	if f.status != 0 && f.status != http.StatusOK {
		w.WriteHeader(f.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(f.caller); err != nil {
		f.t.Errorf("encode: %v", err)
	}
}

func (f *fakeHub) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

// asked returns how many times the hub was called.
func (f *fakeHub) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// agentCaller is the answer the hub gives for an agent's credential: the subject the
// plan's ruling M1 reads the agent id out of, and the invocation the run belongs to.
func agentCaller() hub.Caller {
	return hub.Caller{
		PluginID:     "memory",
		Kind:         "agent",
		Sub:          "agent:a-refiner",
		InvocationID: "inv-1",
		Permissions:  []string{"observability:read"},
	}
}

// contextHeader is the value a request would carry on the console path: the caller,
// base64url without padding, exactly as the hub writes it.
func contextHeader(t *testing.T, caller hub.Caller) string {
	t.Helper()
	body, err := json.Marshal(caller)
	if err != nil {
		t.Fatalf("marshal caller: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(body)
}

// request is a request as the hub leaves it: whatever headers a case names, and
// nothing else.
func request(header http.Header) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	for name, values := range header {
		for _, v := range values {
			r.Header.Add(name, v)
		}
	}
	return r
}

// TestResolveFromContextHeader is case 1: the hub already said who is calling, so
// the resolver answers without leaving the process — which is what keeps a console
// call working while the hub is busy, and what a plugin run on its own has to
// answer from since it has no hub to ask.
func TestResolveFromContextHeader(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	user := hub.Caller{PluginID: "memory", Kind: "user", Sub: "user-7", Username: "dominik"}
	caller, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Context": []string{contextHeader(t, user)},
	}))

	if !ok {
		t.Fatal("Resolve = not ok, want the caller the hub left on the request")
	}
	if caller.Sub != "user-7" || caller.Kind != "user" {
		t.Errorf("caller = %+v, want the caller from the header", caller)
	}
	if got := hubc.asked(); got != 0 {
		t.Errorf("hub called %d times, want 0: the header is the answer already", got)
	}
}

// TestResolveFromCredentialIsCase2 covers the case the hub's agent path arrives in:
// no context, a credential, and the hub as the only source of who it belongs to.
func TestResolveFromCredential(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	caller, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-1"},
	}))

	if !ok {
		t.Fatal("Resolve = not ok, want the caller the hub answers for the credential")
	}
	if caller.Kind != "agent" || caller.Sub != "agent:a-refiner" {
		t.Errorf("caller = %+v, want the agent the hub answered", caller)
	}
	if caller.InvocationID != "inv-1" {
		t.Errorf("InvocationID = %q, want %q", caller.InvocationID, "inv-1")
	}
	if got := hubc.asked(); got != 1 {
		t.Errorf("hub called %d times, want 1", got)
	}
	// The credential goes out as the bearer token of this call and of nobody else's:
	// asking the hub about a caller with the plugin's own identity would be answering
	// a question about a caller from the plugin's own permissions.
	if len(hubc.auth) != 1 || hubc.auth[0] != "Bearer cred-1" {
		t.Errorf("Authorization = %q, want [Bearer cred-1]", hubc.auth)
	}
}

// TestResolvePrefersTheContextHeader pins the order of the two cases on a request
// that carries both. The context is what the hub said about this caller; the
// credential only points at an answer, and a resolver that asked first would put a
// hub round trip in front of an answer it is holding.
func TestResolvePrefersTheContextHeader(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	user := hub.Caller{Kind: "user", Sub: "user-7"}
	caller, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Context":    []string{contextHeader(t, user)},
		"X-Ainsel-Credential": []string{"cred-1"},
	}))

	if !ok || caller.Sub != "user-7" {
		t.Fatalf("Resolve = %+v, ok %v, want the caller from the context", caller, ok)
	}
	if got := hubc.asked(); got != 0 {
		t.Errorf("hub called %d times, want 0", got)
	}
}

// TestResolveDoesNotTrustAnAgentContextHeader is the forgery case. X-Ainsel-Context is
// base64 JSON with nothing signing it, and the hub writes it for a caller in front of a
// console — never for an agent run, which carries only the credential the hub minted for
// it. So a header that names an agent is not evidence of an agent, and it is the one claim
// the plugin must not take on evidence: the agent tools file and read memories under the
// caller's subject, so a header trusted here would let the request choose whose memory it
// touches — including another agent's. An agent's identity comes from the credential, which
// only the hub can answer about, or there is no caller.
func TestResolveDoesNotTrustAnAgentContextHeader(t *testing.T) {
	forged := contextHeader(t, hub.Caller{PluginID: "memory", Kind: "agent", Sub: "agent:victim"})

	t.Run("a claimed agent with no credential is nobody", func(t *testing.T) {
		hubc := &fakeHub{t: t, caller: agentCaller()}
		srv := hubc.serve(t)
		res := New(hub.NewClient(srv.URL))

		caller, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Context": []string{forged},
		}))
		if ok {
			t.Errorf("Resolve = %+v, ok, want nobody: a caller claiming to be an agent has to arrive with a credential", caller)
		}
		if got := hubc.asked(); got != 0 {
			t.Errorf("hub called %d times, want 0 without a credential to ask about", got)
		}
	})

	t.Run("the credential answers, not the header", func(t *testing.T) {
		hubc := &fakeHub{t: t, caller: agentCaller()}
		srv := hubc.serve(t)
		res := New(hub.NewClient(srv.URL))

		caller, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Context":    []string{forged},
			"X-Ainsel-Credential": []string{"cred-1"},
		}))
		if !ok {
			t.Fatal("Resolve = not ok, want the caller the credential belongs to")
		}
		if caller.Sub != "agent:a-refiner" || caller.Kind != "agent" {
			t.Errorf("caller = %+v, want the agent the credential names, not the one the header claims", caller)
		}
		if len(hubc.auth) != 1 || hubc.auth[0] != "Bearer cred-1" {
			t.Errorf("Authorization = %q, want [Bearer cred-1]", hubc.auth)
		}
	})

	t.Run("a credential the hub will not answer for is still nobody", func(t *testing.T) {
		hubc := &fakeHub{t: t, caller: agentCaller(), status: http.StatusUnauthorized}
		srv := hubc.serve(t)
		res := New(hub.NewClient(srv.URL))

		caller, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Context":    []string{forged},
			"X-Ainsel-Credential": []string{"cred-1"},
		}))
		if ok {
			t.Errorf("Resolve = %+v, ok, want nobody: the header cannot stand in for a credential the hub refused", caller)
		}
	})
}

// TestResolveCachesPerCredential is the 5-minute TTL: a caller that asks twice is
// one hub call, and a caller whose answer has gone stale is a fresh one.
func TestResolveCachesPerCredential(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL)).(*resolver)

	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	res.now = func() time.Time { return now }

	header := http.Header{"X-Ainsel-Credential": []string{"cred-1"}}
	if _, ok := res.Resolve(context.Background(), request(header)); !ok {
		t.Fatal("first Resolve = not ok")
	}
	if _, ok := res.Resolve(context.Background(), request(header)); !ok {
		t.Fatal("second Resolve = not ok")
	}
	if got := hubc.asked(); got != 1 {
		t.Fatalf("hub called %d times, want 1 while the answer is valid", got)
	}

	// Still valid one second before the TTL, gone with it: the credential the hub
	// minted is short-lived, and an answer about it cannot outlive the token it
	// describes.
	now = now.Add(ttl - time.Second)
	if _, ok := res.Resolve(context.Background(), request(header)); !ok {
		t.Fatal("Resolve just before the TTL = not ok")
	}
	if got := hubc.asked(); got != 1 {
		t.Errorf("hub called %d times, want the cached answer to still stand", got)
	}

	now = now.Add(time.Second)
	if _, ok := res.Resolve(context.Background(), request(header)); !ok {
		t.Fatal("Resolve after the TTL = not ok")
	}
	if got := hubc.asked(); got != 2 {
		t.Errorf("hub called %d times, want 2 once the answer has expired", got)
	}
}

// TestResolveCachesEachCredentialApart pins the cache key. Two credentials are two
// callers, and one answer served to both is a call that reads somebody else's
// memory.
func TestResolveCachesEachCredentialApart(t *testing.T) {
	first := agentCaller()
	second := hub.Caller{Kind: "agent", Sub: "agent:a-translator", InvocationID: "inv-2"}

	hubc := &fakeHub{t: t, caller: first}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	if _, ok := res.Resolve(context.Background(), request(http.Header{"X-Ainsel-Credential": []string{"cred-1"}})); !ok {
		t.Fatal("first Resolve = not ok")
	}

	// The same hub now answers for a different caller; a cache that ignored the
	// credential would keep answering with the first one.
	hubc.mu.Lock()
	hubc.caller = second
	hubc.mu.Unlock()

	caller, ok := res.Resolve(context.Background(), request(http.Header{"X-Ainsel-Credential": []string{"cred-2"}}))
	if !ok {
		t.Fatal("second Resolve = not ok")
	}
	if caller.Sub != "agent:a-translator" {
		t.Errorf("caller = %+v, want the answer for the second credential", caller)
	}
	if got := hubc.asked(); got != 2 {
		t.Errorf("hub called %d times, want 2 — one per credential", got)
	}
}

// TestResolveDoesNotCacheTheCredential is about where the token is kept. The cache
// lives as long as the token, and a map keyed by the token itself is a map full of
// live credentials for the heap dump of a debugging operator to find.
func TestResolveDoesNotCacheTheCredential(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	credential := "cred-a-live-token"
	res := New(hub.NewClient(srv.URL)).(*resolver)

	if _, ok := res.Resolve(context.Background(), request(http.Header{"X-Ainsel-Credential": []string{credential}})); !ok {
		t.Fatal("Resolve = not ok")
	}

	res.mu.Lock()
	keys := make([]string, 0, len(res.cache))
	for k := range res.cache {
		keys = append(keys, k)
	}
	res.mu.Unlock()

	if len(keys) != 1 {
		t.Fatalf("cache holds %d entries, want 1: %v", len(keys), keys)
	}
	if keys[0] == credential {
		t.Errorf("cache key is the credential itself (%q), want a digest of it", keys[0])
	}
	if len(keys[0]) != 64 || strings.ContainsAny(keys[0], " ") {
		t.Errorf("cache key = %q, want the hex digest of the credential", keys[0])
	}
}

// TestResolveForgetsExpiredEntries bounds the cache. The hub mints a credential per
// call, so the entries arriving are as many as the calls: what keeps the map from
// growing with traffic is that each one leaves again when it expires.
func TestResolveForgetsExpiredEntries(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL)).(*resolver)

	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	res.now = func() time.Time { return now }

	for i := 0; i < maxCached; i++ {
		if _, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Credential": []string{fmt.Sprintf("cred-%d", i)},
		})); !ok {
			t.Fatalf("Resolve %d = not ok", i)
		}
	}

	// Everything in it is expired now, and one more answer has to make room by
	// dropping them rather than by adding to them.
	now = now.Add(ttl + time.Second)
	if _, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-late"},
	})); !ok {
		t.Fatal("late Resolve = not ok")
	}

	res.mu.Lock()
	live := 0
	for _, e := range res.cache {
		if now.Before(e.expires) {
			live++
		}
	}
	stored := len(res.cache)
	res.mu.Unlock()

	if stored > maxCached {
		t.Errorf("cache holds %d entries, want at most %d", stored, maxCached)
	}
	if live != stored {
		t.Errorf("cache holds %d of %d live entries, want the expired ones gone", live, stored)
	}
}

// TestResolveWithoutCaller is case 3: a request the hub left nothing on. tools/list
// has to answer for it — the hub lists a plugin with a request of its own — and the
// resolver's job here is only to say there is nobody to scope a call by.
func TestResolveWithoutCaller(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	if _, ok := res.Resolve(context.Background(), request(nil)); ok {
		t.Error("Resolve = ok, want no caller for a request with neither header")
	}
	if got := hubc.asked(); got != 0 {
		t.Errorf("hub called %d times, want 0 without a credential to ask about", got)
	}
}

// TestResolveUnusableContextHeader falls through to the credential: a context the
// hub did not write is no caller, and a request that also carries a real credential
// should still be answered rather than treated as anonymous.
func TestResolveUnusableContextHeader(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	caller, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Context":    []string{"not base64 at all!"},
		"X-Ainsel-Credential": []string{"cred-1"},
	}))
	if !ok {
		t.Fatal("Resolve = not ok, want the credential to answer")
	}
	if caller.Sub != "agent:a-refiner" {
		t.Errorf("caller = %+v, want the agent the hub answered", caller)
	}
}

// TestResolveHubFailureIsNoCaller: a hub that refuses or cannot be reached leaves
// the resolver with no answer, which is the same shape as no caller and a call the
// tool has to refuse. The failure is not remembered — a hub that was unreachable a
// moment ago may well be back for the next call.
func TestResolveHubFailureIsNoCaller(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "the credential is not good any more", status: http.StatusUnauthorized},
		{name: "the hub is having a moment", status: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hubc := &fakeHub{t: t, caller: agentCaller(), status: tt.status}
			srv := hubc.serve(t)
			res := New(hub.NewClient(srv.URL))

			header := http.Header{"X-Ainsel-Credential": []string{"cred-1"}}
			if _, ok := res.Resolve(context.Background(), request(header)); ok {
				t.Error("Resolve = ok, want no caller when the hub refuses")
			}
			if _, ok := res.Resolve(context.Background(), request(header)); ok {
				t.Error("Resolve = ok on the second call, want the failure uncached")
			}
			if got := hubc.asked(); got != 2 {
				t.Errorf("hub called %d times, want 2 — a failure is not cached", got)
			}
		})
	}

	t.Run("the hub is not there", func(t *testing.T) {
		srv := httptest.NewServer(&fakeHub{t: t, caller: agentCaller()})
		url := srv.URL
		srv.Close()

		res := New(hub.NewClient(url))
		if _, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Credential": []string{"cred-1"},
		})); ok {
			t.Error("Resolve = ok, want no caller when the hub cannot be reached")
		}
	})
}

// TestResolveAnswersWithoutAHub is a plugin started on its own: HUB_URL unset, so
// there is nothing to ask, and the only caller it can know is the one written on the
// request.
func TestResolveAnswersWithoutAHub(t *testing.T) {
	res := New(nil)

	if _, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-1"},
	})); ok {
		t.Error("Resolve = ok, want no caller from a credential with no hub to ask")
	}

	user := hub.Caller{Kind: "user", Sub: "user-7"}
	if _, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Context": []string{contextHeader(t, user)},
	})); !ok {
		t.Error("Resolve = not ok, want the header to answer without a hub")
	}
}

// TestResolveTakesTheInvocationOfThisCall is the stale-answer hazard: the invocation the
// hub answered with is the one the credential was minted for, and the header is the
// invocation of the call in front of the resolver. When both name one the header wins,
// because it is the one about this call.
func TestResolveTakesTheInvocationOfThisCall(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	header := http.Header{
		"X-Ainsel-Credential":    []string{"cred-1"},
		"X-Ainsel-Invocation-Id": []string{"inv-live"},
	}
	caller, ok := res.Resolve(context.Background(), request(header))
	if !ok {
		t.Fatal("Resolve = not ok")
	}
	if caller.InvocationID != "inv-live" {
		t.Errorf("InvocationID = %q, want %q — the header is this call's", caller.InvocationID, "inv-live")
	}

	// And with no header the answer's own id stands — for an answer this run earned. A
	// remembered one carries no run at all, which is what
	// TestResolveCachesTheIdentityNotTheRun pins.
	caller, ok = res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-2"},
	}))
	if !ok {
		t.Fatal("Resolve = not ok")
	}
	if caller.InvocationID != "inv-1" {
		t.Errorf("InvocationID = %q, want %q", caller.InvocationID, "inv-1")
	}
}

// TestResolveCachesTheIdentityNotTheRun is the hazard a remembered answer carries: the hub
// answers a credential with the run it was minted for, and the answer outlives that run. A
// later call that reuses it and names no run of its own would be filed in the earlier one —
// showing up in a run that never made it, in the view the console builds out of exactly that
// id. So what gets remembered is who the caller is, and the run always comes from the request
// in front of the resolver.
func TestResolveCachesTheIdentityNotTheRun(t *testing.T) {
	hubc := &fakeHub{t: t, caller: agentCaller()}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL))

	// Two calls, one credential, two runs: each is answered with the run in front of it.
	for _, want := range []string{"inv-1", "inv-2"} {
		caller, ok := res.Resolve(context.Background(), request(http.Header{
			"X-Ainsel-Credential":    []string{"cred-1"},
			"X-Ainsel-Invocation-Id": []string{want},
		}))
		if !ok {
			t.Fatalf("Resolve = not ok, want the remembered caller for %q", want)
		}
		if caller.InvocationID != want {
			t.Errorf("InvocationID = %q, want %q — this request's own run", caller.InvocationID, want)
		}
	}
	if got := hubc.asked(); got != 1 {
		t.Fatalf("hub called %d times, want the one answer reused for both runs", got)
	}

	// A runtime that sent no id has none, rather than the one the cached answer happened to
	// be read for: an honest "no invocation" is what the row is worth.
	caller, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-1"},
	}))
	if !ok {
		t.Fatal("Resolve = not ok")
	}
	if caller.InvocationID != "" {
		t.Errorf("InvocationID = %q, want none: a cached answer is an identity, not a run", caller.InvocationID)
	}
}

// TestResolveRejectsAnAnswerThatNamesNoCaller: an answer with no kind tells the
// resolver nothing, and a caller whose kind is unknown is a caller no tool may be
// opened for. Caching it would hold that nothing for five minutes.
func TestResolveRejectsAnAnswerThatNamesNoCaller(t *testing.T) {
	hubc := &fakeHub{t: t, caller: hub.Caller{Sub: "agent:a-refiner"}}
	srv := hubc.serve(t)
	res := New(hub.NewClient(srv.URL)).(*resolver)

	if _, ok := res.Resolve(context.Background(), request(http.Header{
		"X-Ainsel-Credential": []string{"cred-1"},
	})); ok {
		t.Error("Resolve = ok, want no caller from an answer with no kind")
	}
	res.mu.Lock()
	size := len(res.cache)
	res.mu.Unlock()
	if size != 0 {
		t.Errorf("cache holds %d entries, want 0: an empty answer is nothing to remember", size)
	}
}

// TestResolveVerifiedTokenCallers is the pluginApi 1.2 rule. The verifier stages the
// signed caller on the request; a user it names is the answer, as the header's was. An
// agent or the plugin's background identity it names still goes to the credential:
// that answer is the subject every stored memory is filed under, and the token spells
// the same caller its own way.
func TestResolveVerifiedTokenCallers(t *testing.T) {
	verified := func(c hub.Caller, header http.Header) *http.Request {
		r := request(header)
		return r.WithContext(hub.WithCaller(r.Context(), c))
	}

	t.Run("a verified user is the answer without a hub call", func(t *testing.T) {
		hubc := &fakeHub{t: t, caller: agentCaller()}
		res := New(hub.NewClient(hubc.serve(t).URL))
		user := hub.Caller{PluginID: "memory", Kind: "user", Sub: "user-1", IsAdmin: true}

		got, ok := res.Resolve(context.Background(), verified(user, http.Header{"X-Ainsel-Credential": []string{"cred-1"}}))
		if !ok || got.Sub != "user-1" || !got.IsAdmin {
			t.Errorf("Resolve = %+v, %v, want the verified user", got, ok)
		}
		if n := hubc.asked(); n != 0 {
			t.Errorf("hub called %d times, want 0 for a verified user", n)
		}
	})

	for _, kind := range []string{"agent", "plugin"} {
		t.Run("a verified "+kind+" resolves through the credential", func(t *testing.T) {
			hubc := &fakeHub{t: t, caller: agentCaller()}
			res := New(hub.NewClient(hubc.serve(t).URL))
			token := hub.Caller{PluginID: "memory", Kind: kind, Sub: kind + ":token-spelling"}

			got, ok := res.Resolve(context.Background(), verified(token, http.Header{"X-Ainsel-Credential": []string{"cred-1"}}))
			if !ok || got.Sub != "agent:a-refiner" {
				t.Errorf("Resolve = %+v, %v, want the credential's answer agent:a-refiner", got, ok)
			}
			if n := hubc.asked(); n != 1 {
				t.Errorf("hub called %d times, want 1", n)
			}
		})
	}
}
