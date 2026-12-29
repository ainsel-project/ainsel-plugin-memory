package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/mark3labs/mcp-go/mcp"
)

// The operator's three reads. Where an agent's tools are scoped to the agent that calls
// them, these name the agent whose memory is looked at — and that name is checked against
// the hub's answer about the caller before anything is read, because an operator may only
// read the agents their groups grant them.
//
// All three are read-only, which is what the manifest's audience says and what the
// annotations below state: operators never change a memory; only a bound dreamer's dream tools do.
// The console reads the same three things over the plugin's API routes; these are the same
// reads offered to a caller working through MCP.
const (
	toolSearchAgentMemories = "search_agent_memories"
	toolListAgentMemories   = "list_agent_memories"
	toolGetMemoryActivity   = "get_memory_activity"
)

// maxActivityRows bounds one read of the activity log. The tool takes no limit argument —
// it is the view of a run or of a recent history, not a paged browse — so the bound is the
// tool's own: a whole history is not an answer anybody can read, and an unbounded read is
// not something to put on a request path.
const maxActivityRows = 100

// errVisibilityMissing is the answer for a plugin with no hub to ask what a caller may see.
// "Everything" is the wrong thing to answer an operator with, so a read says this instead.
var errVisibilityMissing = errors.New("visibility is not configured")

// errActivityMissing is the answer for a plugin with no DATA_DIR: there is no log to read,
// which is not the same as an agent that has made no calls.
var errActivityMissing = errors.New("the activity log is not configured")

// errActivityUnreadable is a log that could not be read. The row's own failure text stays in
// the log and out of the answer, which goes to whoever asked.
const errActivityUnreadable = "the activity log could not be read"

// searchAgentMemoriesTool is the operator's search over one agent's memories.
func searchAgentMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolSearchAgentMemories,
		mcp.WithDescription("Search what one agent has remembered, for the agents you are allowed to read. Read-only: this never adds, changes or forgets a memory. An agent you cannot read comes back as no results."),
		mcp.WithString("agent", mcp.Required(), mcp.Description("The agent whose memory to search, by its resource id, e.g. a-5950e4c3.")),
		mcp.WithString("query", mcp.Required(), mcp.Description("What to look for, as a question or a phrase — not a keyword list.")),
		mcp.WithInteger("limit", mcp.Description("How many memories to return, at most 20. Defaults to 5.")),
		readOnlyHints(),
	)
}

// listAgentMemoriesTool is the operator's browse over one agent's memories.
func listAgentMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolListAgentMemories,
		mcp.WithDescription("List what one agent has remembered, newest first, for the agents you are allowed to read. Read-only. An agent you cannot read comes back as no results."),
		mcp.WithString("agent", mcp.Required(), mcp.Description("The agent whose memory to list, by its resource id, e.g. a-5950e4c3.")),
		mcp.WithInteger("limit", mcp.Description("How many memories to return, at most 100. Defaults to 20.")),
		readOnlyHints(),
	)
}

// getMemoryActivityTool is the read behind the console's views: the memory calls of one run,
// or one agent's recent calls.
func getMemoryActivityTool() mcp.Tool {
	return mcp.NewTool(toolGetMemoryActivity,
		mcp.WithDescription("Read the log of memory calls: one agent's recent calls, or every memory call made in one run. Only calls made by agents you are allowed to read appear. Read-only."),
		mcp.WithString("agent", mcp.Description("Whose recent memory calls to read, by resource id. Give this or invocation_id.")),
		mcp.WithString("invocation_id", mcp.Description("The run to read the memory calls of. Give this or agent.")),
		readOnlyHints(),
	)
}

// -- handlers ---------------------------------------------------------------------

// searchAgent answers an operator's search of another agent's memory.
//
// The order of it is the whole rule: the caller is asked about before mem0 is, so an agent
// they were not granted is never asked about at all.
func (t memoryTools) searchAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	caller, refused := t.operatorCaller(ctx)
	if refused != nil {
		return refused, nil
	}
	agent := strings.TrimSpace(req.GetString("agent", ""))
	if agent == "" {
		// No agent named means no agent to file the call under, which is why this is the
		// one refusal of the three that leaves no row — the agent tools' rule, same reason.
		return mcp.NewToolResultError(`required argument "agent" is missing`), nil
	}
	scope := operatorRead(agent)

	query := strings.TrimSpace(req.GetString("query", ""))
	if query == "" {
		return t.refuse(ctx, scope, toolSearchAgentMemories, "", `required argument "query" is missing`), nil
	}
	topK := limit(req, "limit", defaultSearchLimit, maxSearchLimit)

	readable, err := t.readableAgents(ctx, caller, []string{agent})
	if err != nil {
		return t.refuse(ctx, scope, toolSearchAgentMemories, query, err.Error()), nil
	}
	if !readable[agent] {
		return t.nothingToRead(ctx, scope, toolSearchAgentMemories, query), nil
	}

	return t.run(ctx, scope, toolSearchAgentMemories, query, func(ctx context.Context) ([]mem0.Memory, error) {
		return t.mem.Search(ctx, agent, query, topK)
	}), nil
}

// listAgent is the operator's browse of one agent's page of memories.
func (t memoryTools) listAgent(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	caller, refused := t.operatorCaller(ctx)
	if refused != nil {
		return refused, nil
	}
	agent := strings.TrimSpace(req.GetString("agent", ""))
	if agent == "" {
		return mcp.NewToolResultError(`required argument "agent" is missing`), nil
	}
	scope := operatorRead(agent)
	page := limit(req, "limit", defaultListLimit, maxListLimit)

	readable, err := t.readableAgents(ctx, caller, []string{agent})
	if err != nil {
		return t.refuse(ctx, scope, toolListAgentMemories, "", err.Error()), nil
	}
	if !readable[agent] {
		return t.nothingToRead(ctx, scope, toolListAgentMemories, ""), nil
	}

	return t.run(ctx, scope, toolListAgentMemories, "", func(ctx context.Context) ([]mem0.Memory, error) {
		return t.mem.List(ctx, agent, page)
	}), nil
}

// activity reads the plugin's own log back — one agent's recent calls, or the calls of one
// run — and keeps only the rows of agents this caller may read.
//
// The log is not the thing that decides visibility: it holds rows for every agent the plugin
// has ever seen, and any of them can be named by an argument. So every row that comes out of
// it passes through the same check the memory reads do.
//
// Unlike the two memory reads, this one leaves no row of its own: it read the log, it did not
// use a memory, and a log that filled with rows about being read would say less, not more.
func (t memoryTools) activity(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	caller, refused := t.operatorCaller(ctx)
	if refused != nil {
		return refused, nil
	}
	agent := strings.TrimSpace(req.GetString("agent", ""))
	invocation := strings.TrimSpace(req.GetString("invocation_id", ""))
	if agent == "" && invocation == "" {
		// Not "everything": every agent the log has ever seen is not a list this plugin may
		// hand anybody, and the hub's lookup only answers about names it is given.
		return mcp.NewToolResultError(`give either "agent" or "invocation_id"`), nil
	}
	if t.log == nil {
		return mcp.NewToolResultError(errActivityMissing.Error()), nil
	}

	// When the call names an agent, that is the question, and it is asked before anything is
	// read: an agent the caller cannot see has no rows worth looking for.
	var visible map[string]bool
	if agent != "" {
		v, err := t.readableAgents(ctx, caller, []string{agent})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if !v[agent] {
			return activityResult(nil), nil
		}
		visible = v
	}

	var (
		rows []activity.Entry
		err  error
	)
	if invocation != "" {
		rows, err = t.log.ByInvocation(ctx, invocation)
	} else {
		rows, err = t.log.ByAgent(ctx, agent, maxActivityRows)
	}
	if err != nil {
		return mcp.NewToolResultError(errActivityUnreadable), nil
	}

	// A run's rows name their agents themselves, so that is the list to ask about.
	if visible == nil {
		if visible, err = t.readableAgents(ctx, caller, agentsOf(rows)); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}
	return activityResult(keepReadable(rows, visible, agent)), nil
}

// -- what an operator's call is answered from ------------------------------------------

// operatorCaller is the caller an operator tool may answer.
//
// Only a user: an agent has its own tools, scoped to itself and needing no visibility check,
// and the plugin kind — the hub's own lister — is shown every tool so that listing works, so
// this is where one of its calls gets stopped.
func (t memoryTools) operatorCaller(ctx context.Context) (hub.Caller, *mcp.CallToolResult) {
	caller, ok := hub.CallerFromContext(ctx)
	if !ok {
		return hub.Caller{}, mcp.NewToolResultError("missing caller")
	}
	if caller.Kind != "user" {
		return hub.Caller{}, mcp.NewToolResultError("tool not available for this caller")
	}
	return caller, nil
}

// operatorRead is what an operator's call is filed under: the agent whose memory was looked
// at, and no invocation — an operator's read is not part of a run.
func operatorRead(agent string) agentScope {
	return agentScope{agent: agent}
}

// readableAgents asks the visibility checker which of the candidates this caller may see, and
// answers as a set: the tools read it as "may I read this one", the activity rows as "which of
// you may I show".
//
// A missing checker is a refusal, not a permissive default: nothing here may answer "yes" to
// that question on its own.
func (t memoryTools) readableAgents(ctx context.Context, caller hub.Caller, candidates []string) (map[string]bool, error) {
	if t.vis == nil {
		return nil, errVisibilityMissing
	}
	if len(candidates) == 0 {
		return map[string]bool{}, nil
	}

	visible, err := t.vis.ReadableAgents(ctx, caller, candidates)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(visible))
	for _, name := range visible {
		set[name] = true
	}
	return set, nil
}

// nothingToRead is the answer for an agent the caller was not granted: the same empty list an
// agent with nothing stored gets, and the row that says the call happened. It is not an error,
// because an error would say more than an empty list does — that there is something here, and
// that the caller is the one who may not see it.
func (t memoryTools) nothingToRead(ctx context.Context, scope agentScope, tool, text string) *mcp.CallToolResult {
	t.record(ctx, scope, tool, text, 0, "")
	return jsonResult(nil)
}

// -- the activity rows, as an answer ----------------------------------------------------

// activityJSON is one activity row as the tool's caller reads it. The field names are the
// plugin's API shape — camelCase, the way the hub writes its own — and the text is what the
// log kept, already bounded to the log's own length.
type activityJSON struct {
	ID           int64     `json:"id"`
	Agent        string    `json:"agent"`
	InvocationID string    `json:"invocationId"`
	Tool         string    `json:"tool"`
	Text         string    `json:"text"`
	ResultCount  int       `json:"resultCount"`
	OK           bool      `json:"ok"`
	Error        string    `json:"error"`
	At           time.Time `json:"at"`
}

// activityResult is the answer: the rows in the order they were read back, and an empty list
// rather than a null for a caller that has nothing to show.
func activityResult(entries []activity.Entry) *mcp.CallToolResult {
	rows := make([]activityJSON, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, activityJSON{
			ID:           e.ID,
			Agent:        e.Agent,
			InvocationID: e.InvocationID,
			Tool:         e.Tool,
			Text:         e.Text,
			ResultCount:  e.ResultCount,
			OK:           e.OK,
			Error:        e.Error,
			At:           e.At,
		})
	}

	body, err := json.Marshal(struct {
		Activity []activityJSON `json:"activity"`
	}{Activity: rows})
	if err != nil {
		// A row is marshable by construction; a failure here is a bug in this package.
		return mcp.NewToolResultError("could not encode the answer")
	}
	return mcp.NewToolResultText(string(body))
}

// agentsOf is the distinct agents a page of rows belongs to, in the order they appear — the
// list to ask the hub about when the rows themselves name what they are about.
func agentsOf(rows []activity.Entry) []string {
	seen := make(map[string]bool, len(rows))
	out := make([]string, 0, len(rows))
	for _, e := range rows {
		if e.Agent == "" || seen[e.Agent] {
			continue
		}
		seen[e.Agent] = true
		out = append(out, e.Agent)
	}
	return out
}

// keepReadable is the filter every row of the log passes through on its way to a caller: the
// rows of agents the check listed, and — when the call named one — only that agent's.
func keepReadable(rows []activity.Entry, visible map[string]bool, only string) []activity.Entry {
	kept := make([]activity.Entry, 0, len(rows))
	for _, e := range rows {
		if only != "" && e.Agent != only {
			continue
		}
		// A row whose agent the check did not list is not shown, whatever was asked for: an
		// invocation's rows name their own agents, and any of them may be one this caller
		// was never granted.
		if !visible[e.Agent] {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}
