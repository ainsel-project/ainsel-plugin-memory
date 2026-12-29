// Package visibility answers the one question an operator's read has to answer before it
// reads anything: which of the agents being asked about may this caller see.
//
// The plugin does not decide that, and it cannot. It holds one credential of its own,
// minted for the plugin rather than for the person who happened to ask, and the plugin may
// see every agent — so a lookup made with the plugin's identity answers "everything", which
// is exactly the wrong answer to give a caller. The decision belongs to the hub and is asked
// of it as the caller, through POST /api/v1/plugin-context/visible, and what comes back is
// exactly what the hub listed.
package visibility

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// visiblePath is the hub's lookup: of the names you send, which may this caller read. It is
// open to a plugin caller by contract — the manifest declares agents:read, which is what the
// hub checks — and it answers about the credential it was called with.
const visiblePath = "/api/v1/plugin-context/visible"

// agentResourceType is what is being asked about. v1 has one kind of resource to be visible
// or not: the agents whose memories this plugin reads.
const agentResourceType = "agent"

// maxNamesPerCall is the most the hub accepts in one lookup. It is the hub's ceiling, not
// this plugin's preference: a request naming more comes back refused, so a hub with many
// agents is read in chunks rather than in one call that only works on a small install.
const maxNamesPerCall = 500

// Checker answers which of a list of agents a caller may read.
//
// It is an interface so the tools above it can be handed an answer as well as a hub —
// AllowList is that for a test and for a plugin run on its own — in exactly the way
// caller.Resolver lets a test say who is calling without running a hub.
//
// The caller is the one the hub resolved, and the credential it asks with is the one that
// arrived with the request, staged on ctx by the endpoint. A check made for no caller, or
// with no credential to make it with, is refused rather than answered: those are the two
// shapes of "nobody is asking", and nobody gets an answer about somebody's agents.
type Checker interface {
	// ReadableAgents returns the candidates this caller may read, in the order they were
	// asked about, each once. An agent left out is an agent the caller cannot see — which
	// is answered as an empty result rather than as an error, so that a read of an agent
	// they were not granted tells them nothing about whether it exists.
	//
	// An error means the question could not be asked or answered at all: it is not a "no",
	// and a caller that read it as one would report a hub outage as an empty plugin.
	ReadableAgents(ctx context.Context, c hub.Caller, candidates []string) ([]string, error)
}

// Both implementations of the one contract: the hub's answer, and a developer's.
var (
	_ Checker = AllowList{}
	_ Checker = (*hubChecker)(nil)
	_ Checker = noHub{}
)

// NewChecker returns the Checker for a plugin that reaches the hub through hubc. A nil
// client — HUB_URL unset, which is how a plugin run on its own looks — gives a Checker that
// refuses every check, because there is nobody who could answer one: the reads on the other
// end of it then say they could not tell what the caller may see, rather than reporting an
// agent nobody can see. A lookup is never answered from a guess about who may see what.
func NewChecker(hubc *hub.Client) Checker {
	if hubc == nil {
		return noHub{}
	}
	return &hubChecker{hub: hubc}
}

// noHub is the Checker for a plugin with no hub to ask: every check it is given comes back
// refused, which is the honest answer and the one that cannot leak an agent.
type noHub struct{}

func (noHub) ReadableAgents(context.Context, hub.Caller, []string) ([]string, error) {
	return nil, errors.New("visibility: there is no hub to ask what this caller may see")
}

// hubChecker is the Checker the plugin runs with: the lookup asked of the hub as the caller,
// in chunks the hub will answer.
type hubChecker struct {
	hub *hub.Client
}

// ReadableAgents asks the hub which of the candidates the caller may read — the caller's own
// credential and nothing else, since the answer is about the caller and the plugin's identity
// would see all of them.
//
// The candidates go up in chunks of at most maxNamesPerCall, and the answers come back down
// as one list in the order they were asked about. Only names that were asked about are kept:
// an answer naming something nobody asked for is not evidence of anything, and passing it
// through would be letting a hub — or whatever answered in its place — put an agent on a
// caller's list.
func (h *hubChecker) ReadableAgents(ctx context.Context, c hub.Caller, candidates []string) ([]string, error) {
	// The two guards first, before anything is asked: a lookup with no bearer would be
	// answered 401 (or, worse, with a fallback to the plugin's own identity, which sees
	// everything), and a lookup for a caller nobody resolved is a lookup for nobody.
	credential := hub.CredentialFromContext(ctx)
	if credential == "" {
		return nil, errors.New("visibility: no caller credential to ask the hub with")
	}
	if c.Kind == "" {
		return nil, errors.New("visibility: no caller to check for")
	}

	want := uniqueNames(candidates)
	if len(want) == 0 {
		// Nothing to ask, so nothing to ask about — and the hub hears nothing.
		return []string{}, nil
	}

	visible := make([]string, 0, len(want))
	for start := 0; start < len(want); start += maxNamesPerCall {
		chunk := want[start:min(start+maxNamesPerCall, len(want))]

		var answer struct {
			Visible []string `json:"visible"`
		}
		body := struct {
			ResourceType string   `json:"resourceType"`
			Names        []string `json:"names"`
		}{ResourceType: agentResourceType, Names: chunk}

		if err := h.hub.PostJSON(ctx, credential, visiblePath, body, &answer); err != nil {
			// The failure says the question could not be answered, which the tools pass on
			// as their own refusal. The hub's error text names the path and the status, and
			// never the credential, which travelled in a header.
			return nil, fmt.Errorf("visibility: cannot ask the hub what this caller may see: %w", err)
		}

		// Read back in the asked order rather than as given: the caller's list is the order
		// the answer belongs in, and this is also what keeps an unasked name out of it.
		for _, name := range chunk {
			if slices.Contains(answer.Visible, name) && !slices.Contains(visible, name) {
				visible = append(visible, name)
			}
		}
	}
	return visible, nil
}

// AllowList is a Checker that answers from a list written down rather than from a hub: the
// lookup for a test, and for a plugin run on its own where there is no hub to ask.
//
// It reads the same way the hub's answer does — the candidates the list names, in the order
// they were asked about — so a tool tested against it is tested against the shape it meets in
// the cluster. It is the developer's decision rather than the hub's, which is exactly why it
// belongs to a test and to a standalone run and to nothing on a real install.
type AllowList struct {
	// Agents are the agents this caller may read. Everything else is invisible to them.
	Agents []string
}

// ReadableAgents answers from the list: no hub, no credential, no call.
func (a AllowList) ReadableAgents(_ context.Context, _ hub.Caller, candidates []string) ([]string, error) {
	want := uniqueNames(candidates)

	visible := make([]string, 0, len(want))
	for _, name := range want {
		if slices.Contains(a.Agents, name) {
			visible = append(visible, name)
		}
	}
	return visible, nil
}

// uniqueNames drops the empty names and the repeats, in the order they were asked. A blank
// candidate is not an agent, and a name asked twice would be sent to the hub twice and
// answered twice.
func uniqueNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}
