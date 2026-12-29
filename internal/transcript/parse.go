// Package transcript reads the memory calls a run made out of the run's
// recorded conversation.
//
// It exists for runs made before this plugin — agents that reached their
// memories through the old mem0 MCP server, whose calls the runtime recorded
// as mcp__mem0__<tool>. Those runs wrote no activity row, so the console's
// invocation view has nothing in the log to show and falls back to the
// transcript instead: the hub's
// GET /api/v1/observability/conversations returns the run's messages, and the
// memory calls are the toolCall blocks inside them.
//
// The shape is what the ainsel-runner pi extension stores: each row's content
// is a JSON-serialized string of normalized blocks — an assistant row holds
// {type:"toolCall",id,name,arguments} blocks, a toolResult row holds
// {toolCallId,isError,content}. A call is therefore paired with its result by
// toolCall id, and neither half is required: a run cut off mid-call still
// shows the call, with no result.
//
// Nothing here trusts the transcript beyond reading it: a row that does not
// parse is skipped, and the caller decides what the entries mean — this
// package answers only "which calls in this conversation were memory calls".
package transcript

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
)

// DefaultToolNames are the exact tool names MemoryCalls matches when the
// caller does not name any. A name reaches a transcript as the runtime wrote
// it, so each of these appears in one of the forms the runtimes and the hub
// leave behind — the mcp__server__ prefix is stripped before the comparison
// (see baseToolName), so one entry covers the wrapped and unwritten forms:
//
//   - add_memory, search_memories, list_memories, get_memories,
//     search_memory, get_memory — the memory tools as the old mem0 MCP
//     server's calls arrive (mcp__mem0__search_memories and friends) and as
//     AInsel's own MCP server named its mem0-backed tools before they were
//     removed; agents saw these bare or mcp__wrapped, never prefixed;
//   - memory_add_memory, memory_search_memories, memory_list_memories — this
//     plugin's own agent tools on the operator path, where the hub prefixes
//     the plugin id (mcp__ainsel__memory_search_memories);
//   - memory_search_agent_memories, memory_list_agent_memories,
//     memory_get_memory_activity — this plugin's operator tools on the same
//     path.
//
// Exact names, not prefixes: a prefix like "memory_" would claim any tool
// that merely starts with it — a second plugin's memory_store_something — as
// this plugin's memory activity.
var DefaultToolNames = []string{
	"add_memory",
	"search_memories",
	"list_memories",
	"get_memories",
	"search_memory",
	"get_memory",
	"memory_add_memory",
	"memory_search_memories",
	"memory_list_memories",
	"memory_search_agent_memories",
	"memory_list_agent_memories",
	"memory_get_memory_activity",
}

// MemoryCalls returns one entry per memory call in a conversations response —
// the body of GET /api/v1/observability/conversations — matched by exact tool
// name against toolNames (DefaultToolNames when that is empty), the name
// taken with any mcp__<server>__ wrapper stripped.
//
// Each call is paired with the tool result that answers it (by toolCall id,
// within the same invocation): Text carries the query or content argument
// truncated to activity.MaxTextRunes, ResultCount the array length of the
// result when it parses as one, and OK whether the result came back without
// isError. A call whose result never arrived keeps its row with no count, OK
// false, and Error saying the transcript holds no answer — the transcript says
// the call happened, and that is the fact; the row has to say it cannot tell
// whether the call worked, rather than leaving a reader to read the zeroes as
// an answer the call gave.
//
// The names are read, never written: a caller that keeps DefaultToolNames has
// to be handed the slice itself and must not be able to widen what every later
// call matches by appending to it.
//
// Unparseable input is answered by row, not by view: a row that does not decode
// is skipped, since it is still only one row of the run. Input that never even
// decodes as the envelope is no entries rather than a guess — a transcript the
// plugin cannot read at all is not evidence of anything.
func MemoryCalls(conversation []byte, toolNames []string) []activity.Entry {
	names := toolNames
	if len(names) == 0 {
		names = DefaultToolNames
	}

	var resp conversationResponse
	if err := json.Unmarshal(conversation, &resp); err != nil {
		return nil
	}

	var out []activity.Entry
	// A toolCall id is unique within a run, not across the runs one response
	// may span, so the key is the invocation too. The list holds the calls
	// still waiting for their result, oldest first.
	pending := map[string][]int{}

	for _, raw := range resp.Messages {
		// One row at a time: a row that does not decode — a createdAt in some
		// other layout, a content where a string belongs — costs that row and
		// not the run. The whole view going blank because one row out of
		// hundreds is unreadable is the failure this avoids, and it is the
		// invisible kind: the panel would just say "no memory calls".
		var msg conversationMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Role {
		case "assistant":
			var blocks []contentBlock
			if err := json.Unmarshal([]byte(msg.Content), &blocks); err != nil {
				continue
			}
			for _, b := range blocks {
				if b.Type != "toolCall" || !matchesToolName(b.Name, names) {
					continue
				}
				out = append(out, activity.Entry{
					Agent:        msg.AgentName,
					InvocationID: msg.InvocationID,
					Tool:         b.Name,
					Text:         truncate(argText(b.Arguments)),
					At:           msg.CreatedAt,
				})
				key := pairingKey(msg, b.ID)
				pending[key] = append(pending[key], len(out)-1)
			}
		case "toolResult":
			var tr toolResultContent
			if err := json.Unmarshal([]byte(msg.Content), &tr); err != nil {
				continue
			}
			key := pairingKey(msg, tr.ToolCallID)
			idxs := pending[key]
			if len(idxs) == 0 {
				continue
			}
			e := &out[idxs[0]]
			if len(idxs) == 1 {
				delete(pending, key)
			} else {
				pending[key] = idxs[1:]
			}
			e.ResultCount = resultCount(tr.Content)
			e.OK = !tr.IsError
			// A failed call carries what the tool answered with: the view's
			// contract is that an empty Error means the call worked, and a
			// failed row with nothing to read next to it would contradict the
			// row errNoResult writes for a call that never answered at all.
			if tr.IsError {
				e.Error = truncate(resultText(tr.Content))
			}
		}
	}

	// Whatever is still pending had no result in this conversation. Its row stands —
	// the call happened — with the reason it says nothing written where a reader would
	// otherwise supply one.
	for _, idxs := range pending {
		for _, i := range idxs {
			out[i].Error = errNoResult
		}
	}

	return out
}

// errNoResult is what an unanswered call's row says in its error field.
const errNoResult = "the transcript holds no result for this call"

// conversationResponse is the envelope the conversations handler serves: the
// rows plus their count. The rows are kept raw on purpose: one bad row is one
// bad row, and decoding them one by one is what keeps it from costing the whole
// view (see MemoryCalls). Everything a row carries beyond conversationMessage's
// fields (model, tokens, cost, subject labels) is a fact about the turn, not
// about its memory calls, and stays undecoded.
type conversationResponse struct {
	Messages []json.RawMessage `json:"messages"`
	Total    int               `json:"total"`
}

type conversationMessage struct {
	InvocationID string    `json:"invocationId"`
	AgentName    string    `json:"agentName"`
	Role         string    `json:"role"`
	Content      string    `json:"content"`
	CreatedAt    time.Time `json:"createdAt"`
}

// contentBlock is one normalized block of a row's content. toolCall blocks
// carry id/name/arguments; text blocks carry text; the result's inner blocks
// carry both kinds, so one struct covers them all.
type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Text      string          `json:"text"`
}

// toolResultContent is the serialized body of a toolResult row: which call it
// answers, whether it failed, and the result content — a string or an array
// of blocks, exactly as the runner stored it.
type toolResultContent struct {
	ToolCallID string          `json:"toolCallId"`
	IsError    bool            `json:"isError"`
	Content    json.RawMessage `json:"content"`
}

func pairingKey(msg conversationMessage, callID string) string {
	return msg.InvocationID + "\x00" + callID
}

// matchesToolName reports whether a transcript's tool name is one of the
// known memory tools, compared as an exact name against the name with any
// MCP server wrapper stripped: the runner registers every registry server's
// tools as mcp__<server>__<tool>, so the same tool arrives as
// mcp__mem0__search_memories on one install and search_memories on another,
// and both are the same call.
func matchesToolName(name string, names []string) bool {
	base := baseToolName(name)
	for _, n := range names {
		if base == n {
			return true
		}
	}
	return false
}

// baseToolName strips the mcp__<server>__ wrapper an MCP-capable runtime puts
// around a registry server's tool names (AInsel's runner registers them as
// mcp__<server>__<tool>; AInsel's own docs show mcp__ainsel__list_triggers).
// It cuts at the last "__" rather than the first, because a server or tool
// name may itself contain one. A name without the wrapper — or one that
// starts with mcp__ but names no server to strip — is already the tool's own
// name and comes back untouched.
func baseToolName(name string) string {
	if !strings.HasPrefix(name, "mcp__") {
		return name
	}
	rest := name[len("mcp__"):]
	if i := strings.LastIndex(rest, "__"); i >= 0 {
		return rest[i+2:]
	}
	return name
}

// argText pulls the call's text out of the arguments object: the query for a
// search, the content for an add. Anything else — no such key, a non-string
// value, arguments that are not an object at all — is no text.
func argText(arguments json.RawMessage) string {
	var args map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &args); err != nil {
		return ""
	}
	for _, key := range []string{"query", "content"} {
		raw, ok := args[key]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return ""
}

// resultCount counts what came back: the array length of the result when the
// result parses as one, else 0. An MCP result is a text block whose text is
// the server's own JSON — the old mem0 server answered a search with
// {"results":[...]} and a list with a bare array — so the text of each block
// is tried in turn, and the first that parses as an array (or an object
// holding a "results" array) is the one that counts. A result that is not
// JSON at all — plain prose, a capped fragment — counted 0, which is the
// truth: nothing countable came back.
func resultCount(content json.RawMessage) int {
	if len(content) == 0 {
		return 0
	}

	// A content the runner left as a plain string (the cap passes strings
	// through) is tried directly.
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return countArray(s)
	}

	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return 0
	}
	for _, b := range blocks {
		if b.Type == "text" {
			if n := countArray(b.Text); n > 0 {
				return n
			}
		}
	}
	return 0
}

// countArray reports the length of a result body: a bare JSON array, or an
// object whose "results" is one — the two shapes the mem0 API answers with.
// Anything else has no length, which is 0.
func countArray(body string) int {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return 0
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return 0
	}
	switch t := v.(type) {
	case []any:
		return len(t)
	case map[string]any:
		if rs, ok := t["results"].([]any); ok {
			return len(rs)
		}
	}
	return 0
}

// resultText is the text a tool answered with: the runner keeps a plain string
// as it was, and an MCP result as an array of blocks whose text blocks carry
// the server's answer — the first of them is what to show. An answer with no
// text at all has no text, which is the truth rather than an invented one.
func resultText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(content, &s); err == nil {
		return s
	}
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return ""
	}
	for _, b := range blocks {
		if b.Type == "text" {
			return b.Text
		}
	}
	return ""
}

// truncate bounds an entry's text the way Record does a logged one: the
// transcript can hold a 100 KB document in a single content argument, and an
// entry is a readable note about the call, not a copy of it.
func truncate(s string) string {
	if utf8.RuneCountInString(s) <= activity.MaxTextRunes {
		return s
	}
	return string([]rune(s)[:activity.MaxTextRunes])
}
