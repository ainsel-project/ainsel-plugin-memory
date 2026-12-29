package transcript

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
)

func fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/conversation.json")
	if err != nil {
		t.Fatalf("cannot read fixture: %v", err)
	}
	return data
}

// A run from before the plugin used the old mem0 MCP server: the memory calls
// are only visible in the transcript, as toolCall blocks in assistant rows
// paired with the toolResult rows that answer them.
func TestMemoryCalls_fixture(t *testing.T) {
	got := MemoryCalls(fixture(t), nil)

	if len(got) != 3 {
		t.Fatalf("got %d memory calls, want 3: %+v", len(got), got)
	}

	want := []activity.Entry{
		{Tool: "mcp__mem0__search_memories", Text: "deploy environment", ResultCount: 2},
		{Tool: "mcp__mem0__add_memory", Text: "Production deploys target prod-us-east", ResultCount: 0},
		{Tool: "mcp__mem0__list_memories", Text: "", ResultCount: 3},
	}
	for i, w := range want {
		g := got[i]
		if g.Tool != w.Tool || g.Text != w.Text || g.ResultCount != w.ResultCount {
			t.Errorf("call %d = {Tool:%q Text:%q ResultCount:%d}, want {Tool:%q Text:%q ResultCount:%d}",
				i, g.Tool, g.Text, g.ResultCount, w.Tool, w.Text, w.ResultCount)
		}
	}

	// The rows belong to a specific run and agent, and the transcript knows
	// both — the invocation view needs them to label what it renders.
	for i, g := range got {
		if g.Agent != "a-5950e4c3" {
			t.Errorf("call %d agent = %q, want %q", i, g.Agent, "a-5950e4c3")
		}
		if g.InvocationID != "inv-8f2a41c7" {
			t.Errorf("call %d invocation = %q, want %q", i, g.InvocationID, "inv-8f2a41c7")
		}
		if !g.OK {
			t.Errorf("call %d OK = false, want true (every fixture result came back without isError)", i)
		}
		if g.At.Year() != 2026 {
			t.Errorf("call %d at = %v, want the row's createdAt", i, g.At)
		}
	}
}

// The defaults cover every name a memory call can arrive under, each matched
// exactly on the name left after the mcp__<server>__ wrapper is stripped: the
// old server's (mcp__mem0__search_memories and friends), this plugin's names on
// the operator path (mcp__ainsel__memory_search_memories), and the bare names
// the agent path registers.
func TestMemoryCalls_defaultNames(t *testing.T) {
	conv := convo(
		assistantCall("c1", "mcp__plugin-memory__add_memory", `{"content":"note"}`),
		result("c1", `[{"id":"m1"}]`, false),
		assistantCall("c2", "search_memories", `{"query":"q"}`),
		result("c2", `[]`, false),
		assistantCall("c3", "mcp__mem0__get_memories", `{}`),
		result("c3", `[]`, false),
		assistantCall("c4", "mcp__ainsel__memory_get_memory_activity", `{}`),
		result("c4", `[]`, false),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 4 {
		t.Fatalf("got %d calls, want 4: %+v", len(got), got)
	}
}

// Exact names, not prefixes: a tool that merely starts with a known name is a
// different tool, and the defaults never claim it.
func TestMemoryCalls_exactNamesNotPrefixes(t *testing.T) {
	conv := convo(
		assistantCall("c1", "mcp__other-plugin__memory_store_something", `{"query":"q"}`),
		result("c1", `[]`, false),
		assistantCall("c2", "search_memories_extended", `{"query":"q"}`),
		result("c2", `[]`, false),
	)

	if got := MemoryCalls(conv, nil); len(got) != 0 {
		t.Fatalf("got %+v, want nothing: a tool with a known name only as a prefix is not this plugin's", got)
	}
}

// Explicit names replace the defaults rather than adding to them — the escape
// hatch for an installer whose memory server answered under other names. They
// match the same way: exactly, on the unwrapped name.
func TestMemoryCalls_customNames(t *testing.T) {
	conv := convo(
		assistantCall("c1", "mcp__mem0__search_memories", `{"query":"q"}`),
		result("c1", `[]`, false),
		assistantCall("c2", "mcp__custom__recall", `{"query":"q"}`),
		result("c2", `[]`, false),
		assistantCall("c3", "recall", `{"query":"q"}`),
		result("c3", `[]`, false),
	)

	got := MemoryCalls(conv, []string{"recall"})
	if len(got) != 2 {
		t.Fatalf("got %+v, want the wrapped and bare recall calls", got)
	}
	if got[0].Tool != "mcp__custom__recall" || got[1].Tool != "recall" {
		t.Errorf("matched %q and %q, want mcp__custom__recall and recall", got[0].Tool, got[1].Tool)
	}
}

// A run cut off before the result arrived is still a call: it shows with no
// result count, not missing. What it must not show is silence where the answer
// would be read — a row with OK false and no error tells a reader the call
// answered with nothing, which is a different claim than "the transcript holds
// no answer".
func TestMemoryCalls_callWithoutResult(t *testing.T) {
	conv := convo(assistantCall("c1", "mcp__mem0__search_memories", `{"query":"q"}`))

	got := MemoryCalls(conv, nil)
	if len(got) != 1 {
		t.Fatalf("got %d calls, want 1: %+v", len(got), got)
	}
	if got[0].ResultCount != 0 || got[0].OK {
		t.Errorf("got {ResultCount:%d OK:%v}, want {ResultCount:0 OK:false}", got[0].ResultCount, got[0].OK)
	}
	if got[0].Error != errNoResult {
		t.Errorf("error = %q, want the row saying no result was found", got[0].Error)
	}
}

// Two calls in one assistant row, sharing a toolCall id — which is what a model that
// asked for two tools in one turn leaves behind. The queue keyed by that id answers them
// in the order they arrived, so neither call ends up holding the other's result.
func TestMemoryCalls_twoCallsSharingAnIDAreAnsweredInOrder(t *testing.T) {
	conv := convo(
		rowInv("inv-1", "assistant", mustJSON([]testBlock{
			{Type: "toolCall", ID: "c1", Name: "mcp__mem0__search_memories", Arguments: json.RawMessage(`{"query":"first"}`)},
			{Type: "toolCall", ID: "c1", Name: "mcp__mem0__list_memories"},
		}), time.Unix(0, 0).UTC()),
		resultIn("inv-1", "c1", `[{"id":"m1"}]`, false),
		resultIn("inv-1", "c1", `[{"id":"m1"},{"id":"m2"}]`, false),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2: %+v", len(got), got)
	}
	if got[0].Tool != "mcp__mem0__search_memories" || got[0].ResultCount != 1 || !got[0].OK {
		t.Errorf("first call = {Tool:%q Count:%d OK:%v}, want the search with the one-result answer",
			got[0].Tool, got[0].ResultCount, got[0].OK)
	}
	if got[1].Tool != "mcp__mem0__list_memories" || got[1].ResultCount != 2 || !got[1].OK {
		t.Errorf("second call = {Tool:%q Count:%d OK:%v}, want the list with the two-result answer",
			got[1].Tool, got[1].ResultCount, got[1].OK)
	}
}

// The same toolCall id in two runs is one id twice, not one call: the result from the
// second run answers the second call and leaves the first unanswered. Keying the queue on
// the call id alone would hand inv-2's answer to inv-1 and call the later one the orphan.
func TestMemoryCalls_theSameIDInTwoRunsIsAnsweredSeparately(t *testing.T) {
	call := func(inv string) string {
		return rowInv(inv, "assistant", mustJSON([]testBlock{{
			Type: "toolCall", ID: "c1", Name: "mcp__mem0__search_memories", Arguments: json.RawMessage(`{"query":"q"}`),
		}}), time.Unix(0, 0).UTC())
	}
	conv := convo(call("inv-1"), call("inv-2"), resultIn("inv-2", "c1", `[{"id":"a"},{"id":"b"}]`, false))

	got := MemoryCalls(conv, nil)
	if len(got) != 2 {
		t.Fatalf("got %d calls, want 2: %+v", len(got), got)
	}
	if got[0].InvocationID != "inv-1" || got[0].ResultCount != 0 || got[0].Error != errNoResult {
		t.Errorf("inv-1 call = {Count:%d Error:%q}, want it still waiting for its result",
			got[0].ResultCount, got[0].Error)
	}
	if got[1].InvocationID != "inv-2" || got[1].ResultCount != 2 || !got[1].OK || got[1].Error != "" {
		t.Errorf("inv-2 call = {Count:%d OK:%v Error:%q}, want it answered and clean",
			got[1].ResultCount, got[1].OK, got[1].Error)
	}
}

// A failed call keeps its row — the log's purpose is answering what happened —
// and the row carries what the tool answered with: the view's contract is that
// an empty Error means the call worked, so a failed row has to say why.
func TestMemoryCalls_errorResult(t *testing.T) {
	conv := convo(
		assistantCall("c1", "mcp__mem0__search_memories", `{"query":"q"}`),
		result("c1", `mem0 unreachable`, true),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 1 {
		t.Fatalf("got %d calls, want 1: %+v", len(got), got)
	}
	if got[0].OK {
		t.Errorf("OK = true, want false for an isError result")
	}
	if got[0].Error != "mem0 unreachable" {
		t.Errorf("error = %q, want the text the tool answered with", got[0].Error)
	}
}

// The answer a failed call carries is bounded the same way every other text in
// an entry is: the transcript can hold a whole error dump, the row cannot.
func TestMemoryCalls_errorResultTextIsTruncated(t *testing.T) {
	long := strings.Repeat("x", activity.MaxTextRunes+1000)
	conv := convo(
		assistantCall("c1", "mcp__mem0__search_memories", `{"query":"q"}`),
		result("c1", long, true),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 1 {
		t.Fatalf("got %d calls, want 1", len(got))
	}
	if n := utf8.RuneCountInString(got[0].Error); n != activity.MaxTextRunes {
		t.Errorf("error is %d runes, want %d", n, activity.MaxTextRunes)
	}
}

// A 100 KB document must not come back out of the transcript as a 100 KB
// entry text: the same bound the activity store applies.
func TestMemoryCalls_truncatesLongText(t *testing.T) {
	long := strings.Repeat("é", activity.MaxTextRunes+1000)
	conv := convo(
		assistantCall("c1", "mcp__mem0__add_memory", `{"content":`+quoteJSON(long)+`}`),
		result("c1", `[]`, false),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 1 {
		t.Fatalf("got %d calls, want 1", len(got))
	}
	if n := utf8.RuneCountInString(got[0].Text); n != activity.MaxTextRunes {
		t.Errorf("text is %d runes, want %d", n, activity.MaxTextRunes)
	}
}

// One unreadable row costs its row, not the run: a createdAt in a layout the
// hub never writes, or a content that is not a string, skips that row and the
// memory calls around it still come back. An all-or-nothing decode would answer
// "this run made no memory calls" — the confident wrong answer, and the
// invisible one.
func TestMemoryCalls_aBadRowCostsItsRowNotTheView(t *testing.T) {
	conv := convo(
		assistantCall("c1", "mcp__mem0__search_memories", `{"query":"keep me"}`),
		result("c1", `[{"id":"m1"}]`, false),
		// A row whose createdAt is not RFC3339 — the row the old all-at-once
		// decode used to lose the whole view over.
		`{"invocationId":"inv-x","agentName":"a-1","role":"assistant","content":"[]","createdAt":"20 October 2026"}`,
		// A row whose content is not a string at all.
		`{"invocationId":"inv-x","agentName":"a-1","role":"assistant","content":42,"createdAt":"2026-10-20T09:14:05Z"}`,
		// A row that is not even an object.
		`"just a string"`,
		assistantCall("c2", "mcp__mem0__list_memories", `{}`),
		result("c2", `[{"id":"m1"},{"id":"m2"}]`, false),
	)

	got := MemoryCalls(conv, nil)
	if len(got) != 2 {
		t.Fatalf("got %d calls, want the two good rows: %+v", len(got), got)
	}
	if got[0].Text != "keep me" || got[0].ResultCount != 1 || !got[0].OK {
		t.Errorf("first call = {Text:%q Count:%d OK:%v}, want it answered in full", got[0].Text, got[0].ResultCount, got[0].OK)
	}
	if got[1].Tool != "mcp__mem0__list_memories" || got[1].ResultCount != 2 || !got[1].OK {
		t.Errorf("second call = %+v, want the list with its two results", got[1])
	}
}

// Garbage in, nothing out — never a panic, never a partial guess.
func TestMemoryCalls_malformedInput(t *testing.T) {
	for _, in := range []string{
		"",
		"not json",
		`{"messages": "not an array"}`,
		`{"messages":[{"role":"assistant","content":"{broken"}]}`,
		`{"messages":[{"role":"toolResult","content":"{broken"}]}`,
	} {
		if got := MemoryCalls([]byte(in), nil); got != nil {
			t.Errorf("MemoryCalls(%q) = %+v, want nil", in, got)
		}
	}
}

// The wrapper is cut at the LAST "__", and only when there is a server
// segment to cut: a name that merely starts with mcp__ and names no server is
// already the tool's own name.
func TestBaseToolName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"search_memories", "search_memories"},
		{"mcp__mem0__search_memories", "search_memories"},
		{"mcp__ainsel__memory_get_memory_activity", "memory_get_memory_activity"},
		{"mcp__my__server__search_memories", "search_memories"},
		{"mcp__mem0", "mcp__mem0"},
	} {
		if got := baseToolName(tc.in); got != tc.want {
			t.Errorf("baseToolName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// --- helpers: build conversation bodies in the runner's exact shape ---------
//
// A row's content is a JSON-serialized string of blocks — the shape the
// ainsel-runner writes — so the helpers marshal twice, exactly as the runner
// does.

type testBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Text      string          `json:"text,omitempty"`
}

// assistantCall renders one assistant row whose content holds a single
// toolCall block with the given raw arguments JSON.
func assistantCall(id, name, argsJSON string) string {
	content := mustJSON([]testBlock{{
		Type:      "toolCall",
		ID:        id,
		Name:      name,
		Arguments: json.RawMessage(argsJSON),
	}})
	return row("assistant", content, time.Unix(0, 0).UTC())
}

// result renders one toolResult row answering the call with id callID; the
// inner content is a text block whose text is resultText, as an MCP result
// arrives.
func result(callID, resultText string, isError bool) string {
	content := mustJSON(map[string]any{
		"toolCallId": callID,
		"isError":    isError,
		"content":    []testBlock{{Type: "text", Text: resultText}},
	})
	return row("toolResult", content, time.Unix(0, 0).UTC())
}

// rowInv is row with the invocation named: the same toolCall id in two runs is the case
// the pairing has to tell apart, and every other helper has one run in mind.
func rowInv(invocationID, role, content string, at time.Time) string {
	b, err := json.Marshal(map[string]any{
		"invocationId": invocationID,
		"agentName":    "a-1",
		"role":         role,
		"content":      content,
		"createdAt":    at,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// resultIn is result with the answering row placed in a named run.
func resultIn(invocationID, callID, resultText string, isError bool) string {
	content := mustJSON(map[string]any{
		"toolCallId": callID,
		"isError":    isError,
		"content":    []testBlock{{Type: "text", Text: resultText}},
	})
	return rowInv(invocationID, "toolResult", content, time.Unix(0, 0).UTC())
}

func row(role, content string, at time.Time) string {
	b, err := json.Marshal(map[string]any{
		"invocationId": "inv-x",
		"agentName":    "a-1",
		"role":         role,
		"content":      content,
		"createdAt":    at,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// quoteJSON renders s as a JSON string literal, for splicing into raw
// arguments JSON.
func quoteJSON(s string) string {
	return mustJSON(s)
}

func convo(rows ...string) []byte {
	return []byte(`{"messages":[` + strings.Join(rows, ",") + `],"total":` + strconv.Itoa(len(rows)) + `}`)
}
