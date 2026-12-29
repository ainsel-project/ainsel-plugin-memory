package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
	"github.com/mark3labs/mcp-go/mcp"
)

// The agent's three memory tools. The names are bare, as every tool in this plugin is
// registered: an agent calling through the hub's agent endpoint sees exactly these, and
// only an operator's copy gets the plugin's prefix on it (memory_add_memory), which the
// console builds and nothing here spells out.
//
// All three are scoped to the agent making the call — there is no agent argument on any
// of them, and no argument can bring another agent's memories into view.

// agentSubjectPrefix is the front of a caller's subject that names it as an agent's. The
// rest of the subject is the agent's resource id, which is also the mem0 user_id (ruling
// M1) — so the id comes from the credential and never from an argument.
const agentSubjectPrefix = "agent:"

// The tools' names, spelled once: they are what a caller lists and calls by, and what the
// audience filter in server.go groups them by. A rename has to reach both, and gets to
// them from here.
const (
	toolAddMemory      = "add_memory"
	toolSearchMemories = "search_memories"
	toolListMemories   = "list_memories"
)

// The limits each tool puts on its caller. They are what the tool descriptions promise,
// spelled here rather than repeated there in prose: mem0 answers a page of whatever a
// caller asks for, and a page is worth bounding on the way in rather than after it has
// arrived.
const (
	defaultSearchLimit = 5
	maxSearchLimit     = 20
	defaultListLimit   = 20
	maxListLimit       = 100
)

// errMem0NotConfigured is the answer for a plugin with no MEM0_URL: there is no memory
// to read or write, which the tools say as plainly as a mem0 that could not be reached.
var errMem0NotConfigured = errors.New("mem0 is not configured")

// addMemoryTool is how an agent keeps something for a later run. It is the one tool of
// the three that writes: operators and normal agents never change a memory; only a bound
// dreamer's dream tools do, and an ordinary agent only ever adds.
func addMemoryTool() mcp.Tool {
	return mcp.NewTool(toolAddMemory,
		mcp.WithDescription("Remember something for later runs: one fact, in your own words, worth finding again. What you store is yours alone — no other agent can read it and you cannot store it for another agent."),
		mcp.WithString("content", mcp.Required(), mcp.Description("The fact to remember, written as a statement rather than as a conversation: what you learned, decided, or were told to keep.")),
		mcp.WithObject("metadata", mcp.Description("Optional tags to narrow a later search by, e.g. {\"project\": \"aic\"}. Any JSON object of short strings; it is stored with the memory.")),
		writeHints(),
	)
}

// searchMemoriesTool is the semantic lookup over what this agent stored.
func searchMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolSearchMemories,
		mcp.WithDescription("Search what you have remembered for the facts closest to a question. Use it before asking again: the answer may already be in your memory."),
		mcp.WithString("query", mcp.Required(), mcp.Description("What to look for, as a question or a phrase — not a keyword list.")),
		mcp.WithInteger("limit", mcp.Description("How many memories to return, at most 20. Defaults to 5.")),
		readOnlyHints(),
	)
}

// listMemoriesTool is the browse: everything this agent has stored — in whatever order
// mem0 returns them — for the
// case where the agent does not know what to search for.
func listMemoriesTool() mcp.Tool {
	return mcp.NewTool(toolListMemories,
		mcp.WithDescription("List what you have remembered, when you want to look over it rather than search for one thing. mem0 decides the order; nothing here sorts them."),
		mcp.WithInteger("limit", mcp.Description("How many memories to return, at most 100. Defaults to 20.")),
		readOnlyHints(),
	)
}

// readOnlyHints states the read tools' annotations rather than leaving them to the
// defaults, which a client reads as the worst case: an absent hint is destructive. Both
// tools ask mem0 for what is already there and change nothing, and the same arguments
// give the same answer.
func readOnlyHints() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(true)(t)
		mcp.WithDestructiveHintAnnotation(false)(t)
		mcp.WithIdempotentHintAnnotation(true)(t)
		mcp.WithOpenWorldHintAnnotation(false)(t)
	}
}

// writeHints states add_memory's: it stores something, which is not destroying anything
// (this tool only adds; editing and deleting belong to a dreamer's dream tools), and making the call twice is not
// the same as making it once, so it is not idempotent either.
func writeHints() mcp.ToolOption {
	return func(t *mcp.Tool) {
		mcp.WithReadOnlyHintAnnotation(false)(t)
		mcp.WithDestructiveHintAnnotation(false)(t)
		mcp.WithIdempotentHintAnnotation(false)(t)
		mcp.WithOpenWorldHintAnnotation(false)(t)
	}
}

// memoryTools are the handlers, sharing the things a memory call is answered from: the mem0
// server the memories live on, the log every call leaves a row in, and the answer to which
// agents a caller may read. Any of them may be nil — a plugin with no MEM0_URL has no mem0
// to ask, a plugin with no DATA_DIR has nowhere to write, and a plugin with no hub has
// nobody who could say what a caller may see — and a handler says so rather than pretending
// the agent has nothing stored.
type memoryTools struct {
	mem *mem0.Client
	log *activity.Store

	// vis is whose memory an operator's read may look at. The agent tools never ask it:
	// an agent reading its own memory is scoped by its credential and is not a question
	// anybody else gets to answer. Only the operator's reads go through it.
	vis visibility.Checker

	// binds says which agent a dreamer dreams for, and personas what that agent is for.
	// Both may be nil: with no bindings nobody is a dreamer and the dream tools refuse
	// every caller; with no persona reader a dream context carries an empty persona.
	binds    *dream.Store
	personas PersonaReader

	// excl says which agents have memory turned off. Nil excludes nobody.
	excl ExclusionReader
}

// ExclusionReader answers whether an agent's memory is turned off platform-wide.
type ExclusionReader interface {
	IsExcluded(ctx context.Context, agentID string) (bool, error)
}

// The refusals the exclusion and dreamer checks answer with, spelled once.
const (
	errMemoryOff        = "memory is turned off for this agent"
	errDreamerNoMemory  = "dreamers do not keep memories of their own"
	errSettingsReadFail = "memory settings unavailable"
	errBindingsReadFail = "dream bindings unavailable"
	errTargetExcluded   = "this agent's memory is excluded from dreaming"
)

// agentScope is the pair of facts a call is answered from and recorded under: whose
// memory it is, and which run asked.
type agentScope struct {
	// agent is the calling agent's resource id — the credential subject minus its
	// prefix, which is also the mem0 user_id.
	agent string
	// invocation is the run this call belongs to, empty when the runtime sent no id. It
	// is what the console's invocation view reads the activity log back by.
	invocation string
}

// -- handlers ---------------------------------------------------------------------

// add stores one piece of content as a memory. The content goes to mem0 whole — mem0 is
// what decides what is worth remembering out of it — and the activity row keeps the
// bounded slice the log is built to hold.
func (t memoryTools) add(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scope, refused := t.memoryScope(ctx, toolAddMemory)
	if refused != nil {
		return refused, nil
	}
	content := req.GetString("content", "")
	if strings.TrimSpace(content) == "" {
		// Absent, empty, or nothing but whitespace: there is nothing to remember. The text
		// itself goes to mem0 as the caller wrote it — whitespace and all — because what is
		// worth remembering out of it is mem0's decision, not a trimming here.
		return t.refuse(ctx, scope, toolAddMemory, "", `required argument "content" is missing`), nil
	}
	metadata := optionalMetadata(req)

	return t.run(ctx, scope, toolAddMemory, content, func(ctx context.Context) ([]mem0.Memory, error) {
		return t.mem.Add(ctx, scope.agent, content, metadata)
	}), nil
}

// search is the semantic lookup: the closest memories to a question, scores and all. It is
// the one read that counts as a recall: a search that handed memories back is the agent
// reaching for them, which is the signal the dreamer reads. A list is a browse and an
// operator's search is someone else looking, so neither writes a recall.
func (t memoryTools) search(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scope, refused := t.memoryScope(ctx, toolSearchMemories)
	if refused != nil {
		return refused, nil
	}
	query := req.GetString("query", "")
	if strings.TrimSpace(query) == "" {
		return t.refuse(ctx, scope, toolSearchMemories, "", `required argument "query" is missing`), nil
	}
	topK := limit(req, "limit", defaultSearchLimit, maxSearchLimit)

	// The memories are kept from the call that answered, not from the result: run hands back
	// a tool result, and only a search that actually succeeded has memories to count.
	var found []mem0.Memory
	answered := false
	res, activityID := t.runRecorded(ctx, scope, toolSearchMemories, query, func(ctx context.Context) ([]mem0.Memory, error) {
		ms, err := t.mem.Search(ctx, scope.agent, query, topK)
		if err != nil {
			return nil, err
		}
		found, answered = ms, true
		return ms, nil
	})
	if answered {
		t.recordRecalls(ctx, scope, activityID, found)
	}
	return res, nil
}

// list reads back what the agent has stored, newest page first.
func (t memoryTools) list(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	scope, refused := t.memoryScope(ctx, toolListMemories)
	if refused != nil {
		return refused, nil
	}
	page := limit(req, "limit", defaultListLimit, maxListLimit)

	return t.run(ctx, scope, toolListMemories, "", func(ctx context.Context) ([]mem0.Memory, error) {
		return t.mem.List(ctx, scope.agent, page)
	}), nil
}

// -- the caller behind the call ---------------------------------------------------

// scope resolves the caller the transport staged on the call's context into the agent
// whose memory the tools may touch, or says why the call cannot be answered.
//
// Everything a tool scopes by comes from the caller and nothing from the arguments: an
// agent that names another agent — in user_id, in agent, anywhere — is answered about
// itself, because the identity behind the call is the credential the hub minted, not
// anything the call claims.
//
// A refusal here is the only refusal that leaves no activity row: with no caller there is
// no agent to file a call under, and a row about nobody is not evidence of anything.
func (t memoryTools) scope(ctx context.Context) (agentScope, *mcp.CallToolResult) {
	caller, ok := hub.CallerFromContext(ctx)
	if !ok {
		// Nobody the hub vouches for is behind this call. The plugin has no identity of
		// its own to answer a question about somebody's memory from, so the call stops
		// here rather than answering about the wrong agent.
		return agentScope{}, mcp.NewToolResultError("missing caller")
	}
	if caller.Kind != "agent" {
		// The audience filter is what keeps these tools out of a user's list; this is
		// what keeps them unused when the list did not.
		return agentScope{}, mcp.NewToolResultError("tool not available for this caller")
	}
	// The subject must be a prefixed one, not merely start with something that could
	// be trimmed: a hub answer with kind "agent" and a subject that is not
	// "agent:<id>" is the hub's contract having drifted, and trimming anyway would
	// turn that drift into a memory scoped to whatever the subject happened to say.
	// Refusing is the visible answer.
	agent, ok := strings.CutPrefix(caller.Sub, agentSubjectPrefix)
	if !ok || agent == "" {
		// An agent caller whose subject carries no id cannot be scoped: there is no
		// user_id to ask mem0 about, and guessing one would be inventing a caller.
		return agentScope{}, mcp.NewToolResultError("caller has no agent id")
	}
	// The caller's own id stands unless the request named a different run, which the
	// transport already put on the context for exactly this.
	invocation := caller.InvocationID
	if id := hub.InvocationIDFromContext(ctx); id != "" {
		invocation = id
	}
	return agentScope{agent: agent, invocation: invocation}, nil
}

// memoryScope is scope for the agent's own memory tools: the caller must also have memory
// turned on and must not be a dreamer. Each refusal leaves one activity row under the
// caller's id. A settings or binding read that fails refuses too: it fails closed.
func (t memoryTools) memoryScope(ctx context.Context, tool string) (agentScope, *mcp.CallToolResult) {
	s, refused := t.scope(ctx)
	if refused != nil {
		return agentScope{}, refused
	}
	if t.excl != nil {
		excluded, err := t.excl.IsExcluded(ctx, s.agent)
		if err != nil {
			slog.Warn("memory: cannot read memory settings", "agent", s.agent, "error", err)
			return s, t.refuse(ctx, s, tool, "", errSettingsReadFail)
		}
		if excluded {
			return s, t.refuse(ctx, s, tool, "", errMemoryOff)
		}
	}
	if t.binds != nil {
		isDreamer, err := t.binds.IsDreamer(ctx, s.agent)
		if err != nil {
			slog.Warn("memory: cannot read dream binding", "agent", s.agent, "error", err)
			return s, t.refuse(ctx, s, tool, "", errBindingsReadFail)
		}
		if isDreamer {
			return s, t.refuse(ctx, s, tool, "", errDreamerNoMemory)
		}
	}
	return s, nil
}

// -- one mem0 call, one row -------------------------------------------------------

// run makes the one mem0 call a tool is allowed to make and leaves exactly one activity
// row behind for it, answered or not: "mem0 was down" is a fact about this agent's memory
// that the console has to be able to show.
//
// The call is only made when there is a mem0 to make it to — a handler writes its
// arguments into `call` and does not have to check for a nil client as well. The call
// carries its own deadline: mem0's client puts a 10 s ceiling on every request, so a mem0
// that has stopped answering arrives as a tool error inside the budget the tools promise
// rather than as a hung call.
func (t memoryTools) run(ctx context.Context, scope agentScope, tool, text string, call func(context.Context) ([]mem0.Memory, error)) *mcp.CallToolResult {
	res, _ := t.runRecorded(ctx, scope, tool, text, call)
	return res
}

// runRecorded is run for the tool that has to point at its own activity row — search hangs
// its recalls on it. The id is zero when there is no log or the row could not be written.
func (t memoryTools) runRecorded(ctx context.Context, scope agentScope, tool, text string, call func(context.Context) ([]mem0.Memory, error)) (*mcp.CallToolResult, int64) {
	var memories []mem0.Memory
	failure := ""
	if t.mem == nil {
		failure = errMem0NotConfigured.Error()
	} else if ms, err := call(ctx); err != nil {
		failure = failureText(err)
	} else {
		memories = ms
	}

	id := t.record(ctx, scope, tool, text, len(memories), failure)
	if failure != "" {
		return mcp.NewToolResultError(failure), id
	}
	return jsonResult(memories), id
}

// recordRecalls writes one recall for each memory a search handed back, ranked by where it
// sat in the answer. It runs after the answer is settled, so it cannot change what the agent
// was told, and it can hold the answer back for at most the store's write bound (2 s): a
// failed or timed-out write is logged and the search stands as it was.
//
// A memory with no id has nothing to count a recall against and is skipped; the rank of the
// others stays their position in the answer.
//
// The write is detached from the request the same way a row is, because the recall is a fact
// about the search whether or not the caller is still waiting for it.
func (t memoryTools) recordRecalls(ctx context.Context, scope agentScope, activityID int64, ms []mem0.Memory) {
	if t.log == nil || len(ms) == 0 {
		return
	}
	at := time.Now()
	rs := make([]activity.Recall, 0, len(ms))
	for rank, m := range ms {
		if m.ID == "" {
			continue
		}
		rs = append(rs, activity.Recall{
			ActivityID:   activityID,
			Agent:        scope.agent,
			MemoryID:     m.ID,
			InvocationID: scope.invocation,
			Rank:         rank,
			At:           at,
		})
	}
	if err := t.log.RecordRecalls(context.WithoutCancel(ctx), rs); err != nil {
		// The answer the agent got was still right, and nothing else will notice a recall that
		// was not written, so it goes where the plugin's own problems go.
		slog.Warn("memory: cannot record recalls", "agent", scope.agent, "count", len(rs), "error", err)
	}
}

// refuse answers a call that cannot be made at all — the argument that is not there — and
// still counts as the call it was in the log, because an agent that cannot work out how
// to ask is exactly what the log is read back for.
func (t memoryTools) refuse(ctx context.Context, scope agentScope, tool, text, reason string) *mcp.CallToolResult {
	t.record(ctx, scope, tool, text, 0, reason)
	return mcp.NewToolResultError(reason)
}

// record writes the row. It never turns into a refusal of its own: an agent's answer
// about its memories is not worth holding hostage to a log the plugin could not write,
// and the tool has already decided what to answer by the time this returns.
func (t memoryTools) record(ctx context.Context, scope agentScope, tool, text string, count int, failure string) int64 {
	if t.log == nil {
		return 0
	}
	id, err := t.log.RecordReturningID(context.WithoutCancel(ctx), activity.Entry{
		Agent:        scope.agent,
		InvocationID: scope.invocation,
		Tool:         tool,
		Text:         text,
		ResultCount:  count,
		OK:           failure == "",
		Error:        failure,
	})
	if err != nil {
		// Nothing else is going to notice a log that stopped working — the answer the
		// agent got was still right — so it goes where the plugin's own problems go.
		slog.Warn("memory: cannot record agent tool call", "tool", tool, "agent", scope.agent, "error", err)
	}
	return id
}

// -- the arguments, read the way the tool means them --------------------------------

// limit reads an optional count argument: the default when it is absent or not a
// positive number, and the maximum when the caller asked for more than the tool returns.
// Asking for more than the ceiling is a caller that wants as much as it can get, which
// the ceiling is a fair answer to; a value that is not a number at all falls back to the
// default rather than failing the call over it.
func limit(req mcp.CallToolRequest, name string, def, ceiling int) int {
	n := req.GetInt(name, def)
	switch {
	case n <= 0:
		return def
	case n > ceiling:
		return ceiling
	default:
		return n
	}
}

// optionalMetadata reads the caller's own tags for a stored memory. Anything that is not
// an object is no metadata: the tags are the caller's convenience, and a tool that
// refused to store a memory over a mistyped tag would be losing a fact for a label.
func optionalMetadata(req mcp.CallToolRequest) map[string]any {
	metadata, _ := req.GetArguments()["metadata"].(map[string]any)
	return metadata
}

// -- what a tool says when it cannot answer -----------------------------------------

// failureText is the one phrase that says why a call did not work, in the tool error the
// agent reads and in the row the call leaves behind. It names the kind of failure and
// nothing more: mem0's own error text carries the mem0 address, and a tool result goes to
// whoever asked.
func failureText(err error) string {
	var se *mem0.StatusError
	if errors.As(err, &se) {
		// mem0 was reached and said no — the status is the whole answer.
		return fmt.Sprintf("mem0 returned %d", se.Code)
	}
	if errors.Is(err, errMem0NotConfigured) {
		return errMem0NotConfigured.Error()
	}
	return "mem0 unreachable"
}

// jsonResult hands the memories back as one text part holding JSON: the shape a calling
// agent parses. An empty list is `[]` and not null, so a caller that has nothing stored
// reads the same shape as one that has something.
func jsonResult(memories []mem0.Memory) *mcp.CallToolResult {
	if memories == nil {
		memories = []mem0.Memory{}
	}
	body, err := json.Marshal(struct {
		Memories []mem0.Memory `json:"memories"`
	}{Memories: memories})
	if err != nil {
		// A list of memories is marshable by construction; a failure here is a bug in
		// this package, and says so as a tool error rather than a panic.
		return mcp.NewToolResultError("could not encode the answer")
	}
	return mcp.NewToolResultText(string(body))
}
