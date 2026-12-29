// Package hubapi is the hub as the console's views need it: the agents there are, which
// one a persona is used by, whose run an invocation was, and what that run's transcript
// holds.
//
// These are the four facts the plugin cannot produce of its own — the activity log knows
// what was called, mem0 knows what was remembered, and neither knows what the platform
// has. Every read here goes out with the credential that arrived on the request, so the
// hub answers with exactly what the caller behind it may see and never with everything
// the plugin's own identity would be shown.
//
// It is a package of its own rather than a few more methods on internal/hub because what
// it returns is the console's contract — agent ids, one invocation's agent, the raw
// conversation body for internal/transcript to read — while internal/hub is the wire.
package hubapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

// The hub paths these reads go to, and the permission each one needs from the manifest.
// All four are in the vocabulary the manifest already declares, so a read that came back
// refused means the permission was dropped, not that the path is wrong.
const (
	// agentsPath is `agents:read`: every agent, each with the persona it uses.
	agentsPath = "/api/v1/agents"

	// personasPath is `personas:read`: one persona's name and instructions.
	personasPath = "/api/v1/personas"

	// invocationPath is the prefix of one run's record — `invocations:read`, matched by
	// prefix on the hub's route table.
	invocationPath = "/api/v1/invocations"

	// conversationsPath is the run transcripts — `observability:read`, also matched by
	// prefix, which is what lets a route under /api/v1/observability/ be readable here.
	conversationsPath = "/api/v1/observability/conversations"
)

// agentsPageSize is the largest page the hub's list endpoints answer with. Walking the
// agent list a page at a time is not politeness: the summaries route has to name every
// agent the caller may read, including the ones that have never touched memory, and a
// first page alone would quietly drop everyone past it on a larger install.
const agentsPageSize = 200

// maxAgentPages is how far the page walk will go. It is a stop for a hub that never
// answers a total the list agrees with, not a limit on a real install: 50 pages of 200 is
// more agents than an AInsel install has room for, and a loop that only ends when the hub
// says so is a loop that does not end when the hub is confused.
const maxAgentPages = 50

// conversationLimit is how many messages one conversation read asks for. The hub's own
// default is 100, which is a page of a chat rather than a run: an invocation that made
// forty tool calls has well over a hundred messages, and the fallback view of it would
// show the first ones and call that the whole of it. 500 is the hub's ceiling.
const conversationLimit = 500

// Hub is the hub read as the console's API needs it.
//
// It is an interface so the routes above it can be handed answers as well as a hub — Fake
// is that for a test — in the way visibility.Checker and caller.Resolver are: the reads
// are tested against the shape they meet in the cluster, without running a hub.
//
// Every method takes the credential explicitly rather than reading it off the context,
// because every one of them is about the caller who asked: a lookup made with the
// plugin's own identity here would answer an operator's question with every agent on the
// install. An empty credential is refused by the implementation rather than sent.
type Hub interface {
	// Conversation returns the body of the hub's conversations response for one run — the
	// bytes as the hub wrote them, for internal/transcript to read the memory calls out of.
	// An empty invocationID is refused: unfiltered, that route is the caller's whole
	// telemetry scope, which is not what a view of one run asked for.
	Conversation(ctx context.Context, credential, invocationID string) ([]byte, error)

	// Invocation returns the id of the agent a run belongs to (ruling C3: the resource id,
	// which is also the mem0 user_id its memories are filed under).
	Invocation(ctx context.Context, credential, id string) (agent string, err error)

	// AgentsForPersona returns the agents that use the given persona, each with its id and
	// its display name — the same two names ListAgents hands out.
	AgentsForPersona(ctx context.Context, credential, personaID string) ([]Agent, error)

	// ListAgents returns the agents the caller may read, every one of them — including the
	// agents that have never used memory, which is what lets the overview list an agent
	// rather than only the ones that happen to have a row. Each one comes back with both of
	// its names: the id the plugin reads memory under, and the display name the console
	// shows it by.
	ListAgents(ctx context.Context, credential string) ([]Agent, error)

	// PersonaOf returns the name and instructions of the persona an agent uses, for the
	// dreamer to read how its target is meant to behave. An agent with no persona has empty
	// strings and no error: that is a fact about the agent, not a failure of the read.
	PersonaOf(ctx context.Context, credential, agentID string) (name, text string, err error)
}

// Both implementations of the one contract: the hub, and a developer's.
var (
	_ Hub = (*client)(nil)
	_ Hub = (*Fake)(nil)
)

// New returns the Hub that reads the hub at hubURL — normally HUB_URL, which is unset for
// a plugin run on its own. With no address there is nobody who could answer, so New
// returns no Hub at all rather than one whose every read fails: the routes above it check
// for nil and say they cannot tell what there is to see.
func New(hubURL string) Hub {
	hubc := hub.NewClient(hubURL)
	if hubc == nil {
		return nil
	}
	return &client{hub: hubc}
}

// client is the Hub that talks to a real hub.
type client struct {
	hub *hub.Client
}

// ListAgents reads the whole agent list and returns the agents on it.
//
// Each one arrives with its id as well as its display name, and the two are not
// interchangeable: an AInsel agent is its resource id, and that id is what mem0 knows its
// memories by (ruling C3). A display name is a label a user can change, and memory filed
// under one would be unreachable the moment it was renamed — so the name is read only to
// find out which id a name is a name for, never as the thing memory is filed under.
func (c *client) ListAgents(ctx context.Context, credential string) ([]Agent, error) {
	rows, err := c.agentRows(ctx, credential)
	if err != nil {
		return nil, err
	}
	agents := make([]Agent, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			// An item with no id is not an agent: it cannot be read about, and it would be
			// a name the visibility check had nothing to say about.
			continue
		}
		agents = append(agents, Agent{ID: row.ID, Name: row.Name, PersonaID: row.Persona.ID})
	}
	return agents, nil
}

// AgentsForPersona returns the agents whose persona is personaID.
//
// AInsel has no persona→agents route: docs/api-reference.md gives /api/v1/personas/{id}
// only the version sub-routes (versions, a version, rollback), and the hub's persona
// handler routes nothing else — the direction it knows is persona→owner, for the one
// persona an agent owns. So this is the contract-free equivalent, not a guessed route:
// GET /api/v1/agents — `agents:read`, which the manifest already declares — filtered on
// each item's persona.id. It answers the same question the panel asks, from a route that
// exists, and costs one list read rather than a call that is not there.
func (c *client) AgentsForPersona(ctx context.Context, credential, personaID string) ([]Agent, error) {
	if personaID == "" {
		return nil, errors.New("hubapi: a persona id is required")
	}
	rows, err := c.agentRows(ctx, credential)
	if err != nil {
		return nil, err
	}
	var agents []Agent
	for _, row := range rows {
		if row.ID == "" || row.Persona.ID != personaID {
			continue
		}
		agents = append(agents, Agent{ID: row.ID, Name: row.Name, PersonaID: row.Persona.ID})
	}
	return agents, nil
}

// PersonaOf reads an agent's persona in the two steps the hub's REST allows: the agent
// names its persona (`persona.id`), and the persona route holds the name and the
// instructions. The instructions are the persona's `text` field — the hub's persona
// handler and its create request both call them that.
//
// An agent the hub lists without a persona is answered with empty strings; a persona that
// is named but cannot be read is an error, because "the persona is missing" and "the hub
// refused" are different things for a dreamer deciding what its target is for.
func (c *client) PersonaOf(ctx context.Context, credential, agentID string) (string, string, error) {
	if agentID == "" {
		return "", "", errors.New("hubapi: an agent id is required")
	}
	if err := requireCredential(credential); err != nil {
		return "", "", err
	}

	// Escaped for the reason Invocation escapes its id: it is one path segment, and a value
	// carrying a separator would be a request for a different route.
	var agent agentRow
	if err := c.hub.GetJSON(ctx, credential, agentsPath+"/"+url.PathEscape(agentID), nil, &agent); err != nil {
		return "", "", fmt.Errorf("hubapi: cannot read agent %q: %w", agentID, err)
	}
	if agent.Persona.ID == "" {
		return "", "", nil
	}

	var persona struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if err := c.hub.GetJSON(ctx, credential, personasPath+"/"+url.PathEscape(agent.Persona.ID), nil, &persona); err != nil {
		return "", "", fmt.Errorf("hubapi: cannot read persona %q: %w", agent.Persona.ID, err)
	}
	return persona.Name, persona.Text, nil
}

// Invocation returns the agent a run belongs to, which is what makes an invocation's
// memory activity checkable: the rows of a run belong to an agent, and the caller may or
// may not be allowed to read that agent.
func (c *client) Invocation(ctx context.Context, credential, id string) (string, error) {
	if id == "" {
		return "", errors.New("hubapi: an invocation id is required")
	}
	if err := requireCredential(credential); err != nil {
		return "", err
	}

	var got struct {
		// AgentName is the hub's field for the agent a run ran as, and it holds the
		// resource id — the same value the credential subject and the transcript rows
		// carry (ruling C3).
		AgentName string `json:"agentName"`
	}
	// The id goes in escaped: it arrives from a URL path segment, and a value that
	// carried a separator would otherwise be a request for a different route than the one
	// this one is allowed to make.
	path := invocationPath + "/" + url.PathEscape(id)
	if err := c.hub.GetJSON(ctx, credential, path, nil, &got); err != nil {
		return "", fmt.Errorf("hubapi: cannot read invocation %q: %w", id, err)
	}
	return got.AgentName, nil
}

// Conversation reads one run's transcript, as bytes: internal/transcript reads the memory
// calls out of the body the hub wrote, and re-encoding it here would only be a chance to
// change what it says.
func (c *client) Conversation(ctx context.Context, credential, invocationID string) ([]byte, error) {
	if invocationID == "" {
		return nil, errors.New("hubapi: an invocation id is required")
	}
	if err := requireCredential(credential); err != nil {
		return nil, err
	}

	query := url.Values{
		"invocation": {invocationID},
		"limit":      {strconv.Itoa(conversationLimit)},
	}
	// Decoding into a RawMessage is how the body arrives without being understood here:
	// the decoder takes the whole JSON value, which is exactly the bytes the transcript
	// reader wants to parse itself.
	var body json.RawMessage
	if err := c.hub.GetJSON(ctx, credential, conversationsPath, query, &body); err != nil {
		return nil, fmt.Errorf("hubapi: cannot read the conversation of invocation %q: %w", invocationID, err)
	}
	return body, nil
}

// agentRow is one item of the hub's agent list, reduced to the three fields these reads
// need. Everything else on the item — image, llm, env, status — is a fact about how the
// agent runs, not about whose memory it has. Name is the hub's display name (spec
// displayName): what the console renders an agent by, kept so a caller can label the ids
// these reads answer with.
type agentRow struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Persona struct {
		ID string `json:"id"`
	} `json:"persona"`
}

// agentRows reads every page of the agent list in the hub's order.
func (c *client) agentRows(ctx context.Context, credential string) ([]agentRow, error) {
	if err := requireCredential(credential); err != nil {
		return nil, err
	}

	var all []agentRow
	for page := 1; page <= maxAgentPages; page++ {
		query := url.Values{
			"page":     {strconv.Itoa(page)},
			"pageSize": {strconv.Itoa(agentsPageSize)},
		}
		var answer struct {
			Items []agentRow `json:"items"`
			Total int        `json:"total"`
		}
		if err := c.hub.GetJSON(ctx, credential, agentsPath, query, &answer); err != nil {
			return nil, fmt.Errorf("hubapi: cannot list the agents: %w", err)
		}
		all = append(all, answer.Items...)

		// An empty page is the end of the list whatever the total says — which is also
		// what stops the walk for a hub that leaves total out. Otherwise it ends when the
		// rows read reach the total the hub gave.
		if len(answer.Items) == 0 || len(all) >= answer.Total {
			break
		}
	}
	return all, nil
}

// requireCredential is the rule every read starts with: no bearer means no caller, and a
// read made without one is a read made as the plugin — which sees every agent, and is
// therefore the wrong identity to answer a caller's question with. The routes refuse a
// request that carried nothing before they get here; this is the same rule kept where the
// call is actually made.
func requireCredential(credential string) error {
	if credential == "" {
		return errors.New("hubapi: no caller credential to ask the hub with")
	}
	return nil
}

// Fake is a Hub that answers from what a test seeded, and writes down what it was asked.
// It follows the same rules the real client does — a read with no credential is refused,
// an id that is required and missing is refused — so a route tested against it is tested
// against the answers it will actually get.
type Fake struct {
	// Agents is what the agent list holds: each agent's id, its display name, and the
	// persona it uses.
	Agents []Agent

	// Invocations maps an invocation id to the agent that ran it, for a caller the hub
	// would grant.
	Invocations map[string]string

	// HiddenInvocations names runs that exist but whose agent this caller may not read.
	// It is the hub's own answer, not the plugin's: GET /api/v1/invocations/{id} runs the
	// same visibility rule visibility.Checker asks about (requireRead on the run's agent)
	// and answers a caller it cannot grant with 403 rather than with the agent — so a route
	// that only ever met a caller-blind Invocations map was never tested against the
	// refusal it will actually get. Seeded apart because the fake has no caller to judge but
	// the credential it is handed.
	HiddenInvocations map[string]string

	// Personas maps an agent id to the persona it uses; an agent not in it has none.
	Personas map[string]Persona

	// Conversations holds each run's conversations response body, keyed by invocation id.
	Conversations map[string][]byte

	// Err, when set, is what every read answers with: the hub that is down, or that has
	// refused. Set it to a *hub.StatusError to be the hub saying no.
	Err error

	// Calls records every read in the order it was asked, with the credential and the id it
	// was given: what a test asserts on to see that a route asked as the caller who asked —
	// and not as the plugin, which would see every agent. Read it once the calls under test
	// have returned.
	Calls []string
}

// Agent is one agent the hub lists: its resource id, the display name the console shows it
// by, and the persona it is configured with. The id is the identity of ruling C3 — what a
// memory is filed under and what the visibility check is asked about. The name is the label
// the console shows the agent by; nothing here resolves a name to an id.
type Agent struct {
	ID        string
	Name      string
	PersonaID string
}

// Persona is the name and instructions of a persona, as PersonaOf answers them.
type Persona struct {
	Name string
	Text string
}

func (f *Fake) PersonaOf(_ context.Context, credential, agentID string) (string, string, error) {
	f.record("PersonaOf", credential, agentID)
	if err := f.refuse(credential, agentID, "agent id"); err != nil {
		return "", "", err
	}
	p := f.Personas[agentID]
	return p.Name, p.Text, nil
}

func (f *Fake) Conversation(_ context.Context, credential, invocationID string) ([]byte, error) {
	f.record("Conversation", credential, invocationID)
	if err := f.refuse(credential, invocationID, "invocation id"); err != nil {
		return nil, err
	}
	body, ok := f.Conversations[invocationID]
	if !ok {
		// No transcript for a run the caller named is the hub answering with no messages,
		// which is what the real route says too.
		return []byte(`{"messages":[],"total":0}`), nil
	}
	return body, nil
}

func (f *Fake) Invocation(_ context.Context, credential, id string) (string, error) {
	f.record("Invocation", credential, id)
	if err := f.refuse(credential, id, "invocation id"); err != nil {
		return "", err
	}
	if _, hidden := f.HiddenInvocations[id]; hidden {
		// The run is there and this caller may not read the agent it ran as: the hub's
		// refusal, in the shape the real client hands one back.
		return "", &hub.StatusError{Code: 403}
	}
	agent, ok := f.Invocations[id]
	if !ok {
		// A run nobody knows about: the real client's hub answers that with 404, which the
		// caller reads as a *hub.StatusError. The fake keeps the shape by answering with
		// no agent and no error only for a run it does know; an unknown one refuses.
		return "", &hub.StatusError{Code: 404}
	}
	return agent, nil
}

func (f *Fake) AgentsForPersona(_ context.Context, credential, personaID string) ([]Agent, error) {
	f.record("AgentsForPersona", credential, personaID)
	if err := f.refuse(credential, personaID, "persona id"); err != nil {
		return nil, err
	}
	var agents []Agent
	for _, a := range f.Agents {
		if a.ID == "" || a.PersonaID != personaID {
			continue
		}
		agents = append(agents, a)
	}
	return agents, nil
}

func (f *Fake) ListAgents(_ context.Context, credential string) ([]Agent, error) {
	f.record("ListAgents", credential, "")
	if err := requireCredential(credential); err != nil {
		return nil, err
	}
	if f.Err != nil {
		return nil, f.Err
	}
	agents := make([]Agent, 0, len(f.Agents))
	for _, a := range f.Agents {
		if a.ID != "" {
			agents = append(agents, a)
		}
	}
	return agents, nil
}

// refuse is the fake's share of the real client's guards: a read with no credential, or
// without the id it filters on, is not asked.
func (f *Fake) refuse(credential, id, what string) error {
	if f.Err != nil {
		return f.Err
	}
	if err := requireCredential(credential); err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("hubapi: a %s is required", what)
	}
	return nil
}

// record notes a read, the credential it was made with and the id it filtered on. The
// credential goes in as it was given — the value here is whatever a test seeded, and
// "whose identity did this go out as" is the question a route can get wrong.
func (f *Fake) record(method, credential, id string) {
	f.Calls = append(f.Calls, method+" with "+strconv.Quote(credential)+" for "+id)
}
