// Package caller answers the one question every memory call has to answer before it
// is answered: who is asking.
//
// The hub leaves its answer on every request it proxies, in one of two forms. A
// request made for somebody in front of a console carries the caller itself
// (X-Ainsel-Context); a request made by an agent run, or by the hub on the plugin's
// own behalf, carries only a credential (X-Ainsel-Credential) that names its owner to
// the hub. Either way the identity comes from the hub and not from anything the call
// claims about itself, which is what makes it safe to scope a caller's memories by —
// a tool that read an agent's name out of its own arguments would be letting the
// caller choose whose memory to read.
//
// Which of the two is trusted is not symmetric: the header is readable but not signed, so
// the kinds it is believed for are only the ones the hub writes it for. An agent is not one
// of them — see kindAgent — because whose memory a call may touch is decided by the
// credential and by nothing the request claims about itself.
//
// Nothing here decides what a caller may do. It says who they are, or says that
// nobody did.
package caller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sync"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// contextPath is the hub's answer to "whose credential is this". It is open to any
// plugin caller by contract, and it answers about the credential it was called with —
// so the credential a request arrived with is the one this call goes out with, and a
// caller is never resolved through the plugin's own identity.
const contextPath = "/api/v1/plugin-context"

// ttl is how long one answer about a credential is kept. It is shorter than the
// credential's own lifetime on purpose: an answer that outlived the token it
// describes would be a stale identity served as a current one. Five minutes is long
// enough that a caller who makes several calls in a row asks the hub once, and short
// enough that a credential revoked early is not answered for long after.
const ttl = 5 * time.Minute

// kindAgent is the caller kind the context header is never believed to name.
//
// The hub mints X-Ainsel-Context for a request it proxied for a caller in front of a
// console; an agent's call carries only the credential the hub minted for it, and the hub
// answers that one over GET /api/v1/plugin-context. A header naming an agent is therefore
// not something the hub left behind — and nothing signs it, so a request could name any
// agent it liked. That answer is the one this plugin must not take on the request's word:
// the agent tools file and read a caller's memories under the caller's subject (ruling M1),
// so trusting the header here would let a caller choose whose memory it touches, and the
// whole agent scope would rest on the cluster boundary alone.
const kindAgent = "agent"

// kindPlugin is the plugin's own background identity. Since pluginApi 1.2 the signed
// token names it on the hub's background calls, where no header ever did; it goes on
// to the credential like an agent does, so the answer for those calls is the one the
// hub's plugin-context route gives — the same as before the token existed.
//
// The signed token would be believable for both kinds. They stay on the credential
// anyway because the credential's answer is what every stored memory is filed under:
// switching an agent's subject to the token's spelling of it would orphan its memories.
const kindPlugin = "plugin"

// maxCached bounds the cache. The hub mints a credential per call, so entries arrive
// as fast as calls do; the expiry is what keeps the map the size of the callers who
// are here now rather than the size of the traffic. The ceiling is the backstop for
// a burst — a plugin that made a thousand calls in five minutes should not be
// holding a thousand identities — and going over it costs a hub call, nothing more.
const maxCached = 256

// Resolver answers who is calling, from what the hub left on the request.
//
// It is an interface so the endpoint can be handed an answer as well as a hub: the
// resolver is the only part of the plugin that talks to the hub about identity, and a
// test of the tools should not have to run a hub to say who is calling.
type Resolver interface {
	// Resolve returns the caller behind a request, and whether there was one to
	// find. There is not one when the hub left nothing usable: no header, a header
	// it did not write, a credential it would not answer for, or no hub to ask. That
	// is an answer rather than a failure — a plugin run on its own has no hub and is
	// not broken — and what to do about a call with no caller is the tool's
	// decision, not the resolver's.
	Resolve(ctx context.Context, r *http.Request) (hub.Caller, bool)
}

// resolver is the Resolver the plugin runs with: the context header read off the
// request, and the credential asked about at the hub.
type resolver struct {
	// hub is the way to the hub, and nil is a plugin with no hub behind it: the
	// header still answers, and a credential has nothing to be answered by.
	hub *hub.Client

	// ttl and now are the cache's clock. now is there so an expiry can be tested
	// without waiting for one.
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	cache map[string]entry
}

// entry is one remembered answer and the moment it stops being worth reusing.
type entry struct {
	caller  hub.Caller
	expires time.Time
}

// New returns the Resolver for a plugin that reaches the hub through hubc. A nil
// client — HUB_URL unset, which is how a plugin run on its own looks — answers from
// the request alone.
func New(hubc *hub.Client) Resolver {
	return &resolver{
		hub:   hubc,
		ttl:   ttl,
		now:   time.Now,
		cache: map[string]entry{},
	}
}

// Resolve reads the caller off a request the way the hub left it: what the hub
// already said about this caller, then what the hub would say about its credential,
// then nobody. A header naming an agent counts as the hub having said nothing about
// the caller — an agent is always the credential's answer (kindAgent).
func (r *resolver) Resolve(ctx context.Context, req *http.Request) (hub.Caller, bool) {
	// 1. The context the hub wrote is the answer, and reading it costs nothing: the
	// console path always carries it, so this is the common answer for a person. An agent
	// the header names is not an answer (kindAgent): it goes on to the credential, which
	// is the only thing that can prove one.
	if caller, ok := hub.CallerFromRequest(req); ok && caller.Kind != kindAgent && caller.Kind != kindPlugin {
		return withInvocation(caller, req), true
	}

	// 2. A credential is a pointer to an answer the hub holds.
	credential := hub.CredentialFromRequest(req)
	if credential == "" || r.hub == nil {
		// 3. Neither: nothing to scope this call by.
		return hub.Caller{}, false
	}

	key := cacheKey(credential)
	if cached, ok := r.get(key); ok {
		return withInvocation(cached, req), true
	}

	var caller hub.Caller
	if err := r.hub.GetJSON(ctx, credential, contextPath, nil, &caller); err != nil {
		// A hub that refuses, or cannot be reached, has said nothing, which is the
		// same shape as nobody having called. It is not remembered: the next call
		// may find the hub back, and a cached refusal would answer for five
		// minutes after the hub returned.
		return hub.Caller{}, false
	}
	// An answer that does not say what kind of caller this is says nothing about who
	// they are, and the tools open for a kind they can name.
	if caller.Kind == "" {
		return hub.Caller{}, false
	}

	r.put(key, withoutRun(caller))
	return withInvocation(caller, req), true
}

// withoutRun is the answer as it is worth remembering: who the caller is, with no run
// attached to it. The invocation the hub answered with belongs to the run the credential
// was minted for, and an answer lives on past that run — remembered as the next call's, it
// would file calls in a run that never made them, in the console's one view of what a run
// used. The run of a call comes from that call's own header and nowhere else.
func withoutRun(caller hub.Caller) hub.Caller {
	caller.InvocationID = ""
	return caller
}

// withInvocation stamps a resolved caller with the invocation this request belongs
// to. The header is the id of the call in front of the resolver; an answer the hub gave
// just now also carries the id of the run its credential was minted for, which is the
// same run. A remembered answer carries no run at all (withoutRun), so what a cached
// caller can be stamped with is this request's header.
//
// The header wins when both name one, because it is the one about this call.
func withInvocation(caller hub.Caller, req *http.Request) hub.Caller {
	if id := hub.InvocationIDFromRequest(req); id != "" {
		caller.InvocationID = id
	}
	return caller
}

// cacheKey is the credential's digest rather than the credential. A cache keyed by
// live bearer tokens is a pile of credentials waiting for a heap dump or a debug
// print to show; keyed by a digest it answers the same questions and holds nothing
// anybody could call the hub with.
func cacheKey(credential string) string {
	sum := sha256.Sum256([]byte(credential))
	return hex.EncodeToString(sum[:])
}

// get returns a remembered answer while it is still valid, and drops one that is
// not. A lookup that finds an expired entry is a miss, and the entry goes, so a
// credential the hub stopped answering for does not sit in the map until the next
// write clears it.
func (r *resolver) get(key string) (hub.Caller, bool) {
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()

	e, ok := r.cache[key]
	if !ok {
		return hub.Caller{}, false
	}
	if !now.Before(e.expires) {
		delete(r.cache, key)
		return hub.Caller{}, false
	}
	return e.caller, true
}

// put remembers an answer for as long as the credential that earned it is worth
// asking about.
func (r *resolver) put(key string, caller hub.Caller) {
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()

	// Expired entries leave on the way in: this is the one moment the map is walked,
	// and it comes round as often as new callers arrive.
	for k, e := range r.cache {
		if !now.Before(e.expires) {
			delete(r.cache, k)
		}
	}
	// Full of answers that are still valid: this one goes unanswered for rather than
	// pushing somebody else's out. The answer is still given — it just costs the next
	// call a trip to the hub.
	if len(r.cache) >= maxCached {
		return
	}
	r.cache[key] = entry{caller: caller, expires: now.Add(r.ttl)}
}
