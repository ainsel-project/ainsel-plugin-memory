package activity

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// openTest opens a store in a fresh temp directory and closes it when the test
// ends. Every test starts from an empty database, so what it reads back is only
// ever what it wrote.
func openTest(t *testing.T) *Store {
	t.Helper()

	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// base is the timestamp the fixtures are built around: a fixed moment rather
// than time.Now, so a test that asserts on ordering or on the since boundary
// says the same thing on every machine and in every timezone.
var base = time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)

// entry builds one activity row the way a tool call would: the agent id the
// credential named, the tool that ran, and when it ran.
func entry(agent, tool, invocationID string, at time.Time) Entry {
	return Entry{
		Agent:        agent,
		InvocationID: invocationID,
		Tool:         tool,
		Text:         tool + " text",
		ResultCount:  1,
		OK:           true,
		At:           at,
	}
}

// entryWithText is entry with the text the tools were handed, which is the field
// the truncation rule is about.
func entryWithText(agent, tool, invocationID string, at time.Time, text string) Entry {
	e := entry(agent, tool, invocationID, at)
	e.Text = text
	return e
}

// recordAll records rows in the order given, failing the test on the first
// error — most tests below need several rows and none of them cares about the
// bookkeeping.
func recordAll(t *testing.T, s *Store, entries ...Entry) {
	t.Helper()

	for i, e := range entries {
		if err := s.Record(context.Background(), e); err != nil {
			t.Fatalf("Record(%d): %v", i, err)
		}
	}
}

// TestRecordTruncatesLongText is the 100 KB case: an agent can hand the tools a
// whole document, and the log must keep a bounded slice of it. The text is
// multibyte on purpose — the bound is 500 runes, not 500 bytes, so a query in a
// multibyte script keeps all 500 of its characters and the stored string stays
// valid UTF-8 rather than ending in half a rune.
func TestRecordTruncatesLongText(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	// 4 bytes per rune ("メ" is 3, the brain is 4) — comfortably over 100 KB.
	long := strings.Repeat("メモ🧠", 100_000/8+1)
	if len(long) < 100_000 {
		t.Fatalf("fixture is only %d bytes, want at least 100 KB", len(long))
	}

	e := entry("a-1", "add_memory", "inv-1", base)
	e.Text = long
	if err := s.Record(ctx, e); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ByInvocation returned %d entries, want 1: %+v", len(got), got)
	}
	if utf8.RuneCountInString(got[0].Text) != MaxTextRunes {
		t.Errorf("stored text is %d runes, want %d", utf8.RuneCountInString(got[0].Text), MaxTextRunes)
	}
	if want := string([]rune(long)[:MaxTextRunes]); got[0].Text != want {
		t.Errorf("stored text is not the first %d runes of the input", MaxTextRunes)
	}
	if !utf8.ValidString(got[0].Text) {
		t.Error("stored text is not valid UTF-8 — the cut landed inside a rune")
	}
}

// TestRecordKeepsShortTextBoundedAtTheLimit pins the boundary: exactly the
// limit survives whole, one rune more is the first thing that gets dropped. The
// off-by-one a byte-counting truncation gets wrong is exactly here.
func TestRecordKeepsShortTextBoundedAtTheLimit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	// One under the limit, exactly at it, one over — all multibyte, so a
	// byte-based bound would shrink every one of them.
	under := strings.Repeat("é", MaxTextRunes-1)
	atLimit := under + "é"
	over := atLimit + "é"

	recordAll(t, s,
		entryWithText("a-1", "search_memories", "inv-1", base, under),
		entryWithText("a-1", "search_memories", "inv-1", base.Add(time.Minute), atLimit),
		entryWithText("a-1", "search_memories", "inv-1", base.Add(2*time.Minute), over),
	)

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ByInvocation returned %d entries, want 3: %+v", len(got), got)
	}
	wantTexts := []string{under, atLimit, atLimit}
	for i, want := range wantTexts {
		if got[i].Text != want {
			t.Errorf("entry %d: stored text is %d runes, want %d runes (%q...)",
				i, utf8.RuneCountInString(got[i].Text), utf8.RuneCountInString(want), want[:8])
		}
	}
}

// TestByInvocationReturnsRowsInTimeOrder is the run timeline the console and
// get_memory_activity show: oldest first, whatever order the rows arrived in —
// and rows of another invocation never leak into it.
func TestByInvocationReturnsRowsInTimeOrder(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "search_memories", "inv-2", base.Add(time.Minute)),
		entry("a-1", "list_memories", "inv-1", base.Add(2*time.Minute)),
		entry("a-1", "add_memory", "inv-1", base),
		entry("a-1", "search_memories", "inv-1", base.Add(time.Minute)),
	)

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ByInvocation returned %d entries, want 3: %+v", len(got), got)
	}
	wantTools := []string{"add_memory", "search_memories", "list_memories"}
	for i, tool := range wantTools {
		if got[i].Tool != tool {
			t.Errorf("entry %d: tool = %q, want %q (rows are not in time order)", i, got[i].Tool, tool)
		}
		if got[i].InvocationID != "inv-1" {
			t.Errorf("entry %d: invocation id = %q, want inv-1", i, got[i].InvocationID)
		}
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].At.After(got[i].At) {
			t.Errorf("entry %d (%s) is after entry %d (%s)", i-1, got[i-1].At, i, got[i].At)
		}
	}
}

// TestByInvocationOrdersIdenticalTimestampsByArrival covers the case the
// timestamp alone cannot settle: two calls in the same millisecond still have
// to read back in the order they happened.
func TestByInvocationOrdersIdenticalTimestampsByArrival(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "search_memories", "inv-1", base),
		entry("a-1", "add_memory", "inv-1", base),
	)

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ByInvocation returned %d entries, want 2: %+v", len(got), got)
	}
	if got[0].Tool != "search_memories" || got[1].Tool != "add_memory" {
		t.Errorf("entries came back as %q, want [search_memories add_memory]",
			[]string{got[0].Tool, got[1].Tool})
	}
}

// TestByInvocationOnAnUnknownInvocation is the shape of "this run has no log":
// an empty list, not an error and not nil — the caller decides whether to fall
// back to the transcript, and it needs to be able to tell "empty" from
// "nothing asked".
func TestByInvocationOnAnUnknownInvocation(t *testing.T) {
	s := openTest(t)

	got, err := s.ByInvocation(context.Background(), "inv-missing")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if got == nil {
		t.Fatal("ByInvocation returned nil, want an empty slice")
	}
	if len(got) != 0 {
		t.Errorf("ByInvocation returned %d entries, want 0: %+v", len(got), got)
	}
}

// TestByInvocationOnTheEmptyID refuses nothing but answers nothing: a caller
// whose run had no invocation id gets no rows rather than the whole log.
func TestByInvocationOnTheEmptyID(t *testing.T) {
	s := openTest(t)
	recordAll(t, s, entry("a-1", "search_memories", "", base))

	got, err := s.ByInvocation(context.Background(), "")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("ByInvocation(\"\") returned %d entries, want 0: %+v", len(got), got)
	}
}

// TestByAgentIsNewestFirstWithALimit is an agent's recent activity: the last few calls,
// newest first, and the limit is what bounds the page.
func TestByAgentIsNewestFirstWithALimit(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "add_memory", "inv-1", base),
		entry("a-1", "search_memories", "inv-2", base.Add(3*time.Minute)),
		entry("a-1", "list_memories", "inv-3", base.Add(2*time.Minute)),
		entry("a-2", "search_memories", "inv-4", base.Add(4*time.Minute)),
	)

	got, err := s.ByAgent(ctx, "a-1", 2)
	if err != nil {
		t.Fatalf("ByAgent: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ByAgent returned %d entries, want 2: %+v", len(got), got)
	}
	want := []string{"search_memories", "list_memories"}
	for i, tool := range want {
		if got[i].Tool != tool {
			t.Errorf("entry %d: tool = %q, want %q", i, got[i].Tool, tool)
		}
	}

	// No limit means "all of them" — the caller that wants everything asks for
	// everything instead of guessing a number.
	all, err := s.ByAgent(ctx, "a-1", 0)
	if err != nil {
		t.Fatalf("ByAgent(unlimited): %v", err)
	}
	if len(all) != 3 {
		t.Errorf("ByAgent with limit 0 returned %d entries, want 3: %+v", len(all), all)
	}
}

// TestByAgentOnAnUnknownAgent is the other empty answer: an agent that never
// used memory has an empty log, which is what the panel shows rather than an
// error naming an agent the caller may not even be able to see.
func TestByAgentOnAnUnknownAgent(t *testing.T) {
	s := openTest(t)

	got, err := s.ByAgent(context.Background(), "a-none", 10)
	if err != nil {
		t.Fatalf("ByAgent: %v", err)
	}
	if got == nil {
		t.Fatal("ByAgent returned nil, want an empty slice")
	}
	if len(got) != 0 {
		t.Errorf("ByAgent returned %d entries, want 0: %+v", len(got), got)
	}
}

// TestSummariesIncludesAgentsWithNoActivity is the overview's "these agents
// exist and never touched memory" row: an agent with no activity comes back
// with zero counters and a nil LastUsed, so the UI can say "never" instead of
// having to infer it from a missing row.
func TestSummariesIncludesAgentsWithNoActivity(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "search_memories", "inv-1", base),
		entry("a-1", "add_memory", "inv-1", base.Add(time.Minute)),
	)

	got, err := s.Summaries(ctx, []string{"a-1", "a-2"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Summaries returned %d rows, want 2: %+v", len(got), got)
	}

	if got[0].Agent != "a-1" || got[0].Searches != 1 || got[0].Stores != 1 {
		t.Errorf("Summaries for a-1 = %+v, want 1 search and 1 store", got[0])
	}
	if got[0].LastUsed == nil || !got[0].LastUsed.Equal(base.Add(time.Minute)) {
		t.Errorf("Summaries for a-1: LastUsed = %v, want %s", got[0].LastUsed, base.Add(time.Minute))
	}

	second := got[1]
	if second.Agent != "a-2" {
		t.Errorf("Summaries row 1 = %q, want a-2", second.Agent)
	}
	if second.Searches != 0 || second.Stores != 0 || second.Lists != 0 {
		t.Errorf("Summaries for a-2 = %+v, want all counters zero", second)
	}
	if second.LastUsed != nil {
		t.Errorf("Summaries for a-2: LastUsed = %v, want nil", second.LastUsed)
	}
}

// TestSummariesRefusesTheEmptyAgentName: an empty agent name is not an agent.
// Record takes it — a call can arrive without a name, and losing the row would
// be worse — but asking for it by name must not answer with the counts of every
// nameless call, which is what a plain IN (”) would do.
func TestSummariesRefusesTheEmptyAgentName(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("", "add_memory", "inv-0", base),
		entry("", "search_memories", "inv-0", base.Add(time.Minute)),
		entry("a-1", "search_memories", "inv-1", base.Add(2*time.Minute)),
	)

	got, err := s.Summaries(ctx, []string{"", "a-1"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Summaries returned %d rows, want 1 (the empty name is not an agent): %+v", len(got), got)
	}
	if got[0].Agent != "a-1" {
		t.Errorf("Summaries row = %q, want only a-1", got[0].Agent)
	}

	// Asked for on its own, "" is answered as the nothing it is — not as a row of
	// counts that look like some agent's.
	got, err = s.Summaries(ctx, []string{""}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries with only the empty name: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Summaries([\"\"]) returned %+v, want no rows", got)
	}
}

// TestSummariesCountsEachToolIntoItsColumn pins the mapping between the tools
// the plugin registers and the columns the overview shows — and keeps the
// operator mirrors out of it: they are filed under the agent whose memory an
// operator read, and that read is not the agent using its memory.
func TestSummariesCountsEachToolIntoItsColumn(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "search_memories", "inv-1", base),
		entry("a-1", "search_memories", "inv-2", base.Add(time.Minute)),
		entry("a-1", "add_memory", "inv-3", base.Add(2*time.Minute)),
		entry("a-1", "list_memories", "inv-4", base.Add(3*time.Minute)),
		entry("a-1", "search_agent_memories", "inv-5", base.Add(4*time.Minute)),
		entry("a-1", "list_agent_memories", "inv-6", base.Add(5*time.Minute)),
	)

	got, err := s.Summaries(ctx, []string{"a-1"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Summaries returned %d rows, want 1: %+v", len(got), got)
	}
	want := AgentSummary{Searches: 2, Stores: 1, Lists: 1}
	if got[0].Searches != want.Searches || got[0].Stores != want.Stores || got[0].Lists != want.Lists {
		t.Errorf("counters = %+v, want %+v", got[0], want)
	}
	// LastUsed is the agent's own last call — the later operator reads do not
	// move it, or the overview would read an operator's browse as the agent
	// being active.
	if got[0].LastUsed == nil || !got[0].LastUsed.Equal(base.Add(3*time.Minute)) {
		t.Errorf("LastUsed = %v, want %s", got[0].LastUsed, base.Add(3*time.Minute))
	}
}

// TestSummariesIgnoresOperatorReads is the shared-install failing scenario: an
// operator browsing an agent that has never called a memory tool must leave that
// agent at zero counters and "never", not at a history it never had.
func TestSummariesIgnoresOperatorReads(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	before, err := s.Summaries(ctx, []string{"a-ops"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}

	recordAll(t, s,
		entry("a-ops", "search_agent_memories", "", base),
		entry("a-ops", "search_agent_memories", "", base.Add(time.Minute)),
		entry("a-ops", "list_agent_memories", "", base.Add(2*time.Minute)),
		entry("a-ops", "get_memory_activity", "", base.Add(3*time.Minute)),
	)

	after, err := s.Summaries(ctx, []string{"a-ops"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(before) != 1 || len(after) != 1 {
		t.Fatalf("want one row before and after, got %d and %d", len(before), len(after))
	}
	if after[0].Searches != 0 || after[0].Stores != 0 || after[0].Lists != 0 {
		t.Errorf("counters after operator reads = %+v, want all zero", after[0])
	}
	if after[0].LastUsed != nil {
		t.Errorf("LastUsed = %v, want nil: an operator's browse is not the agent using memory", after[0].LastUsed)
	}

	// The rows are still there for the list that shows the tool name — ByAgent
	// is where a reader can tell whose call it was.
	rows, err := s.ByAgent(ctx, "a-ops", 0)
	if err != nil {
		t.Fatalf("ByAgent: %v", err)
	}
	if len(rows) != 4 {
		t.Errorf("ByAgent returned %d rows, want the 4 operator reads kept", len(rows))
	}
}

// TestSummariesOnlyCountsSinceThen is the 7d window the overview asks for: a
// call before the window is not counted and does not set LastUsed, so an agent
// whose only run was last month still shows as never used.
func TestSummariesOnlyCountsSinceThen(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	recordAll(t, s,
		entry("a-1", "search_memories", "inv-1", base),
		entry("a-1", "add_memory", "inv-2", base.Add(24*time.Hour)),
	)

	got, err := s.Summaries(ctx, []string{"a-1"}, base.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Summaries returned %d rows, want 1: %+v", len(got), got)
	}
	if got[0].Searches != 0 {
		t.Errorf("Searches = %d, want 0 (the search is before the window)", got[0].Searches)
	}
	if got[0].Stores != 1 {
		t.Errorf("Stores = %d, want 1", got[0].Stores)
	}
	if got[0].LastUsed == nil || !got[0].LastUsed.Equal(base.Add(24*time.Hour)) {
		t.Errorf("LastUsed = %v, want %s", got[0].LastUsed, base.Add(24*time.Hour))
	}
}

// TestSummariesAsksForNoAgents is the empty overview: no rows, no error, and no
// dependence on what is in the log.
func TestSummariesAsksForNoAgents(t *testing.T) {
	s := openTest(t)
	recordAll(t, s, entry("a-1", "search_memories", "inv-1", base))

	got, err := s.Summaries(context.Background(), nil, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if got == nil {
		t.Fatal("Summaries returned nil, want an empty slice")
	}
	if len(got) != 0 {
		t.Errorf("Summaries returned %d rows, want 0: %+v", len(got), got)
	}
}

// TestSummariesNamesEachAgentOnce is the lazy caller: the same agent requested
// twice is one row, so the UI never renders it twice.
func TestSummariesNamesEachAgentOnce(t *testing.T) {
	s := openTest(t)
	recordAll(t, s, entry("a-1", "add_memory", "inv-1", base))

	got, err := s.Summaries(context.Background(), []string{"a-1", "a-1"}, time.Time{})
	if err != nil {
		t.Fatalf("Summaries: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Summaries returned %d rows, want 1: %+v", len(got), got)
	}
	if got[0].Agent != "a-1" || got[0].Stores != 1 {
		t.Errorf("Summaries = %+v, want one a-1 row with 1 store", got[0])
	}
}

// TestEveryEntryFieldRoundTrips is the drift guard on the schema. It records the
// reflection-filled entry and requires it back unchanged, so a field added to
// Entry without a column fails here: Record and the reads would keep writing
// and reading the old column list and the new field would vanish with no
// compile error and no other test failing. It also assigns IDs, because the
// reader is the only place a caller ever learns the id its row got.
func TestEveryEntryFieldRoundTrips(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	e := filledEntry(t, "a-1")
	if err := s.Record(ctx, e); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, err := s.ByInvocation(ctx, e.InvocationID)
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ByInvocation returned %d entries, want 1: %+v", len(got), got)
	}
	if got[0].ID == 0 {
		t.Error("entry has no id: the reads must return the id the row got")
	}

	back := got[0]
	back.ID = 0 // the id is the store's, not the caller's
	want := e
	want.At = want.At.UTC() // the log rounds its timestamps to UTC
	if !reflect.DeepEqual(back, want) {
		// Name the fields that got lost, so the failure says which column is
		// missing rather than just that the two entries differ.
		b := reflect.ValueOf(back)
		w := reflect.ValueOf(want)
		for i := 0; i < w.NumField(); i++ {
			if !reflect.DeepEqual(b.Field(i).Interface(), w.Field(i).Interface()) {
				t.Errorf("field %s did not round-trip: got %v, want %v",
					w.Type().Field(i).Name, b.Field(i).Interface(), w.Field(i).Interface())
			}
		}
	}
}

// filledEntry fills every field of Entry with a distinct non-zero value, found
// by reflection rather than written out by hand. A field of a kind it cannot
// fill fails the test by name: that is the point. When someone adds a field to
// Entry they have to teach this fill and a column in store.go together,
// otherwise the round-trip above fails instead of the field silently vanishing
// on every Record.
func filledEntry(t *testing.T, agent string) Entry {
	t.Helper()

	v := reflect.New(reflect.TypeOf(Entry{})).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		switch f.Type {
		case reflect.TypeOf(""):
			// Distinct per field, so a column that reads back the wrong value
			// shows up as a mismatch, not as two fields agreeing by accident.
			v.Field(i).SetString("fill-" + f.Name)
		case reflect.TypeOf(0):
			v.Field(i).SetInt(int64(i + 1))
		case reflect.TypeOf(int64(0)):
			v.Field(i).SetInt(int64(1000 + i))
		case reflect.TypeOf(false):
			v.Field(i).SetBool(true)
		case reflect.TypeOf(time.Time{}):
			v.Field(i).Set(reflect.ValueOf(base.Add(time.Duration(i) * time.Second)))
		default:
			t.Fatalf("Entry field %s has type %s, which this fill cannot set; "+
				"teach filledEntry this type and give the field a column in "+
				"store.go — until then the store drops it on every record", f.Name, f.Type)
		}
	}

	// ID is the store's to assign, and Text has to stay under the truncation
	// bound or the round-trip would be a truncation test instead.
	v.FieldByName("ID").SetInt(0)
	v.FieldByName("Text").SetString("a query the agent actually asked")
	e := v.Interface().(Entry)
	e.Agent = agent
	return e
}

// TestReopenKeepsData is the point of the log being a file: the pod restarts and
// the history the console shows is still there.
func TestReopenKeepsData(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(first): %v", err)
	}
	e := entry("a-1", "search_memories", "inv-1", base)
	if err := s.Record(ctx, e); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(second): %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close(reopened): %v", err)
		}
	})

	got, err := reopened.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ByInvocation after reopen returned %d entries, want 1: %+v", len(got), got)
	}
	if got[0].Tool != "search_memories" || !got[0].At.Equal(base) {
		t.Errorf("entry after reopen = %+v, want the recorded search at %s", got[0], base)
	}
}

// TestRecordKeepsAFailedCall is the half of the contract that makes the log
// useful when mem0 is down: the failure is a row too, with ok=false and the
// error the agent got.
func TestRecordKeepsAFailedCall(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	e := entry("a-1", "search_memories", "inv-1", base)
	e.OK = false
	e.Error = "mem0 unreachable"
	e.ResultCount = 0
	if err := s.Record(ctx, e); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ByInvocation returned %d entries, want 1: %+v", len(got), got)
	}
	if got[0].OK {
		t.Error("OK = true, want false")
	}
	if got[0].Error != "mem0 unreachable" {
		t.Errorf("Error = %q, want the message the agent got", got[0].Error)
	}
	if got[0].ResultCount != 0 {
		t.Errorf("ResultCount = %d, want 0", got[0].ResultCount)
	}
}

// TestRecordFillsInTheMissingTimestamp is the caller that has no invocation
// context and passes no time: a row nobody timestamped would sort before every
// other row and never show up in a since window, so the store stamps it now.
func TestRecordFillsInTheMissingTimestamp(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	before := time.Now().Add(-time.Minute)
	e := entry("a-1", "add_memory", "inv-1", time.Time{})
	if err := s.Record(ctx, e); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, err := s.ByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ByInvocation returned %d entries, want 1: %+v", len(got), got)
	}
	if got[0].At.Before(before) || got[0].At.After(time.Now()) {
		t.Errorf("At = %s, want now", got[0].At)
	}
}

// TestOpenRejectsAnEmptyDir is the misconfiguration guard: an empty data dir
// would otherwise mean a database nobody can find, in a pod that deletes
// whatever the chart did not mount.
func TestOpenRejectsAnEmptyDir(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") succeeded, want an error")
	}
}

// TestRecordOutlivesACancelledCaller is one half of the promise the tool
// handlers rely on: the row belongs to a call whose caller has already hung
// up — the mem0 write already happened, and the log has to keep its row
// anyway. Record therefore ignores the caller's cancellation.
func TestRecordOutlivesACancelledCaller(t *testing.T) {
	s := openTest(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := s.Record(ctx, entry("a-1", "search_memories", "inv-gone", base)); err != nil {
		t.Fatalf("Record with a cancelled caller: %v", err)
	}
	rows, err := s.ByInvocation(context.Background(), "inv-gone")
	if err != nil {
		t.Fatalf("ByInvocation: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("ByInvocation returned %d rows, want the one the cancelled caller wrote", len(rows))
	}
}

// TestRecordGivesUpOnAStoreThatWillNotTakeTheRow is the other half: with the
// one pooled connection held, Record stops on its own deadline instead of
// waiting forever — an unbounded write there is an unbounded block for every
// read queued behind it on the same connection, the invocation panel
// included. This test waits out the store's write timeout.
func TestRecordGivesUpOnAStoreThatWillNotTakeTheRow(t *testing.T) {
	s := openTest(t)

	// Hold the single connection: nothing else can reach the database while
	// this transaction is open.
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO activity (agent, invocation_id, tool, text, result_count, ok, error, at) VALUES ('a-hold', 'inv-hold', 'hold', '', 0, 0, '', 1)`); err != nil {
		t.Fatalf("holding write: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- s.Record(context.Background(), entry("a-1", "add_memory", "inv-blocked", base))
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Record wrote while the store held its only connection; want it to give up")
		}
	case <-time.After(recordWriteTimeout + 3*time.Second):
		t.Fatalf("Record is still waiting after its own %v deadline — the write is unbounded", recordWriteTimeout)
	}

	// And the store still works once the block clears: what timed out was one
	// write, not the database.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if err := s.Record(context.Background(), entry("a-1", "add_memory", "inv-after", base)); err != nil {
		t.Fatalf("Record after the block cleared: %v", err)
	}
}

// recallAt builds one recall the way the search handler would: the agent whose
// search it was, the memory it returned, and when the search ran.
func recallAt(agent, memoryID, invocationID string, rank int, at time.Time) Recall {
	return Recall{Agent: agent, MemoryID: memoryID, InvocationID: invocationID, Rank: rank, At: at}
}

// TestRecordRecallsAndStats is the count the dreamer reads: every search that
// returned a memory adds one, and the last time it did is the newest of them.
// An id the agent never recalled is still answered, with zeros, so the caller
// can tell "never recalled" from "not asked".
func TestRecordRecallsAndStats(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	t0 := base
	t1 := base.Add(time.Hour)
	if err := s.RecordRecalls(ctx, []Recall{recallAt("a-1", "m-1", "inv-1", 0, t0), recallAt("a-1", "m-2", "inv-1", 1, t0)}); err != nil {
		t.Fatalf("RecordRecalls(t0): %v", err)
	}
	if err := s.RecordRecalls(ctx, []Recall{recallAt("a-1", "m-1", "inv-2", 2, t1)}); err != nil {
		t.Fatalf("RecordRecalls(t1): %v", err)
	}

	got, err := s.RecallStats(ctx, "a-1", []string{"m-1", "m-2", "m-3"})
	if err != nil {
		t.Fatalf("RecallStats: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("RecallStats returned %d entries, want one per asked id: %+v", len(got), got)
	}
	if st := got["m-1"]; st.MemoryID != "m-1" || st.Count != 2 || st.Last == nil || !st.Last.Equal(t1) {
		t.Errorf("m-1 = %+v, want Count 2 and Last %s", st, t1)
	}
	if st := got["m-2"]; st.Count != 1 || st.Last == nil || !st.Last.Equal(t0) {
		t.Errorf("m-2 = %+v, want Count 1 and Last %s", st, t0)
	}
	if st := got["m-3"]; st.MemoryID != "m-3" || st.Count != 0 || st.Last != nil {
		t.Errorf("m-3 = %+v, want Count 0 and nil Last", st)
	}
}

// TestRecallStatsIsPerAgent: a memory one agent recalled is not evidence about
// another agent's use of it — the dreamer judges each agent's own searches.
func TestRecallStatsIsPerAgent(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.RecordRecalls(ctx, []Recall{recallAt("a-2", "m-1", "inv-1", 0, base)}); err != nil {
		t.Fatalf("RecordRecalls: %v", err)
	}

	got, err := s.RecallStats(ctx, "a-1", []string{"m-1"})
	if err != nil {
		t.Fatalf("RecallStats: %v", err)
	}
	if st := got["m-1"]; st.Count != 0 || st.Last != nil {
		t.Errorf("a-1's m-1 = %+v, want zero: the recall was a-2's", st)
	}
}

// TestRecordRecallsCountsADuplicateOnce: one search that returns the same memory
// twice is still one recall of it. The first rank is the one kept.
func TestRecordRecallsCountsADuplicateOnce(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.RecordRecalls(ctx, []Recall{
		recallAt("a-1", "m-1", "inv-1", 0, base),
		recallAt("a-1", "m-1", "inv-1", 3, base),
	}); err != nil {
		t.Fatalf("RecordRecalls: %v", err)
	}

	got, err := s.RecallStats(ctx, "a-1", []string{"m-1"})
	if err != nil {
		t.Fatalf("RecallStats: %v", err)
	}
	if st := got["m-1"]; st.Count != 1 {
		t.Errorf("m-1 Count = %d, want 1: a duplicate inside one call is one recall", st.Count)
	}
}

// TestRecallsByInvocation is the run's view of its own searches: only the asked
// run's recalls come back, in the order they were written, with every field the
// row holds. The empty id of a runtime that sent none answers with nothing.
func TestRecallsByInvocation(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.RecordRecalls(ctx, []Recall{
		recallAt("a-1", "m-1", "inv-1", 0, base),
		recallAt("a-1", "m-2", "inv-1", 1, base),
	}); err != nil {
		t.Fatalf("RecordRecalls(inv-1): %v", err)
	}
	if err := s.RecordRecalls(ctx, []Recall{recallAt("a-2", "m-9", "inv-2", 0, base.Add(time.Minute))}); err != nil {
		t.Fatalf("RecordRecalls(inv-2): %v", err)
	}

	got, err := s.RecallsByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("RecallsByInvocation(inv-1): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d recalls for inv-1, want 2: %+v", len(got), got)
	}
	for i, want := range []Recall{
		{Agent: "a-1", MemoryID: "m-1", InvocationID: "inv-1", Rank: 0},
		{Agent: "a-1", MemoryID: "m-2", InvocationID: "inv-1", Rank: 1},
	} {
		g := got[i]
		if g.Agent != want.Agent || g.MemoryID != want.MemoryID || g.InvocationID != want.InvocationID || g.Rank != want.Rank {
			t.Errorf("recall %d = %+v, want %+v", i, g, want)
		}
		if g.At.IsZero() {
			t.Errorf("recall %d has no time on it", i)
		}
	}

	none, err := s.RecallsByInvocation(ctx, "")
	if err != nil {
		t.Fatalf("RecallsByInvocation(empty): %v", err)
	}
	if none == nil || len(none) != 0 {
		t.Errorf("empty id answered %#v, want an empty non-nil slice", none)
	}
}

// TestRecallTrackingSinceIsSetOnceAndSurvivesReopen: "tracking started" is a
// fact about the plugin, not about a process. The first open stamps it; a later
// open must not overwrite it, including after a restart. The stamp has one-second
// resolution, so reopening a few milliseconds later would show the same value
// even if the schema overwrote it. The test therefore plants an old sentinel
// between the two opens and checks the second open returns it unchanged.
func TestRecallTrackingSinceIsSetOnceAndSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(first): %v", err)
	}
	since1, err := s.RecallTrackingSince(ctx)
	if err != nil {
		t.Fatalf("RecallTrackingSince(first): %v", err)
	}
	if d := time.Since(since1); d < -5*time.Second || d > 5*time.Second {
		t.Errorf("tracking start = %s, want within 5s of now", since1)
	}

	// A sentinel no real stamp could hold: 2001-01-01 UTC, in nanoseconds, as the
	// schema writes it. If a later open rewrote the row, the sentinel is gone.
	sentinel := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.db.ExecContext(ctx,
		`UPDATE meta SET value = ? WHERE key = 'recall_tracking_since';`, sentinel.UnixNano()); err != nil {
		t.Fatalf("plant sentinel: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(second): %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close(reopened): %v", err)
		}
	})
	since2, err := reopened.RecallTrackingSince(ctx)
	if err != nil {
		t.Fatalf("RecallTrackingSince(second): %v", err)
	}

	if !since2.Equal(sentinel) {
		t.Errorf("tracking start after reopen = %s, want the planted %s: the second open overwrote it", since2, sentinel)
	}
}

// TestRecordRecallsOutlivesACancelledCaller mirrors TestRecordOutlivesACancelledCaller:
// the search already answered its agent, and the recall row belongs to that
// search, not to the connection that asked for it.
func TestRecordRecallsOutlivesACancelledCaller(t *testing.T) {
	s := openTest(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := s.RecordRecalls(ctx, []Recall{recallAt("a-1", "m-1", "inv-gone", 0, base)}); err != nil {
		t.Fatalf("RecordRecalls with a cancelled caller: %v", err)
	}
	got, err := s.RecallStats(context.Background(), "a-1", []string{"m-1"})
	if err != nil {
		t.Fatalf("RecallStats: %v", err)
	}
	if st := got["m-1"]; st.Count != 1 {
		t.Errorf("m-1 Count = %d, want the one the cancelled caller wrote", st.Count)
	}
}

// TestRecallsCarryTheirSearchRow: a recall points at the activity row of the search that
// produced it. RecordReturningID hands back that row's id, the recalls store it, and
// RecallsByInvocation reads it back.
func TestRecallsCarryTheirSearchRow(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	id, err := s.RecordReturningID(ctx, entry("a-1", "search_memories", "inv-1", base))
	if err != nil {
		t.Fatalf("RecordReturningID: %v", err)
	}
	rows, err := s.ByInvocation(ctx, "inv-1")
	if err != nil || len(rows) != 1 || rows[0].ID != id {
		t.Fatalf("ByInvocation = %+v, %v; want the one row with id %d", rows, err, id)
	}

	r := recallAt("a-1", "m-1", "inv-1", 0, base)
	r.ActivityID = id
	if err := s.RecordRecalls(ctx, []Recall{r}); err != nil {
		t.Fatalf("RecordRecalls: %v", err)
	}
	got, err := s.RecallsByInvocation(ctx, "inv-1")
	if err != nil || len(got) != 1 {
		t.Fatalf("RecallsByInvocation = %+v, %v", got, err)
	}
	if got[0].ActivityID != id {
		t.Errorf("ActivityID = %d, want %d", got[0].ActivityID, id)
	}
}

// changeAt builds one change the way a dream tool would: the dreamer and target
// agents, the run, the tool that made the change, the memory it touched, and when.
func changeAt(dreamer, tool, invocationID, memoryID string, at time.Time) Change {
	return Change{
		Dreamer:      dreamer,
		Target:       "a-1",
		InvocationID: invocationID,
		Tool:         tool,
		MemoryID:     memoryID,
		Before:       "before " + memoryID,
		After:        "",
		Reason:       "test",
		At:           at,
	}
}

// TestRecordChangesKeepsFullBeforeText: the before-text is the only way back from
// a dream change, so it is stored whole. A 5,000-rune memory is ten times the
// activity log's bound and must come back unchanged, not cut to MaxTextRunes.
func TestRecordChangesKeepsFullBeforeText(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	before := strings.Repeat("記憶🧠", 5000/3+1)
	before = string([]rune(before)[:5000])
	if n := utf8.RuneCountInString(before); n != 5000 {
		t.Fatalf("fixture is %d runes, want 5000", n)
	}

	c := changeAt("d-1", "update_memory", "inv-1", "m-1", base)
	c.Before = before
	c.After = "sharper"
	if err := s.RecordChanges(ctx, []Change{c}); err != nil {
		t.Fatalf("RecordChanges: %v", err)
	}

	got, err := s.ChangesByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ChangesByInvocation: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d changes, want 1: %+v", len(got), got)
	}
	if got[0].Before != before {
		t.Errorf("before-text came back %d runes, want the full 5000 unchanged", utf8.RuneCountInString(got[0].Before))
	}
	if got[0].After != "sharper" || got[0].Reason != "test" || got[0].MemoryID != "m-1" || got[0].Tool != "update_memory" {
		t.Errorf("change = %+v, want the fields it was written with", got[0])
	}
}

// TestForgottenSinceCountsOnlyDeletesInWindow: the forget cap is a count of
// memories a dreamer deleted in the window. Merges and sharpenings are changes,
// not forgets, and a delete older than the window does not count.
func TestForgottenSinceCountsOnlyDeletesInWindow(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	now := base
	since := now.Add(-24 * time.Hour)
	if err := s.RecordChanges(ctx, []Change{
		changeAt("d-1", "delete_memories", "inv-1", "m-1", now),
		changeAt("d-1", "delete_memories", "inv-1", "m-2", now.Add(time.Minute)),
		changeAt("d-1", "delete_memories", "inv-0", "m-3", now.Add(-25*time.Hour)),
		changeAt("d-1", "merge_memories", "inv-1", "m-4", now),
		// Another dreamer's forget for the same target counts; one for another target does not.
		changeAt("d-2", "delete_memories", "inv-2", "m-5", now),
		withTarget(changeAt("d-1", "delete_memories", "inv-1", "m-6", now), "t-other"),
	}); err != nil {
		t.Fatalf("RecordChanges: %v", err)
	}

	got, err := s.ForgottenSince(ctx, "a-1", since)
	if err != nil {
		t.Fatalf("ForgottenSince: %v", err)
	}
	if got != 3 {
		t.Errorf("ForgottenSince = %d, want 3: three deletes of a-1 in the window, the old delete, the merge and the other target do not count", got)
	}
}

// TestChangesByInvocationInOrder: the change log of one run reads back in the
// order the changes happened, with the ties broken by arrival. An unknown id
// and the empty id both answer with no rows, never the whole table.
func TestChangesByInvocationInOrder(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()

	if err := s.RecordChanges(ctx, []Change{
		changeAt("d-1", "update_memory", "inv-1", "m-late", base.Add(time.Hour)),
		changeAt("d-1", "delete_memories", "inv-1", "m-early", base),
	}); err != nil {
		t.Fatalf("RecordChanges(first): %v", err)
	}
	if err := s.RecordChanges(ctx, []Change{
		changeAt("d-1", "merge_memories", "inv-1", "m-tie-1", base.Add(time.Minute)),
		changeAt("d-1", "merge_memories", "inv-1", "m-tie-2", base.Add(time.Minute)),
		changeAt("d-1", "delete_memories", "inv-2", "m-other", base),
	}); err != nil {
		t.Fatalf("RecordChanges(second): %v", err)
	}

	got, err := s.ChangesByInvocation(ctx, "inv-1")
	if err != nil {
		t.Fatalf("ChangesByInvocation: %v", err)
	}
	wantIDs := []string{"m-early", "m-tie-1", "m-tie-2", "m-late"}
	if len(got) != len(wantIDs) {
		t.Fatalf("got %d changes, want %d: %+v", len(got), len(wantIDs), got)
	}
	for i, want := range wantIDs {
		if got[i].MemoryID != want {
			t.Errorf("change %d = %q, want %q", i, got[i].MemoryID, want)
		}
		if got[i].ID == 0 {
			t.Errorf("change %d has no id assigned", i)
		}
	}

	none, err := s.ChangesByInvocation(ctx, "inv-unknown")
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("unknown id = %#v, %v; want an empty non-nil slice", none, err)
	}
	empty, err := s.ChangesByInvocation(ctx, "")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("empty id = %#v, %v; want an empty non-nil slice", empty, err)
	}
}

func withTarget(c Change, target string) Change {
	c.Target = target
	return c
}

func TestChangeCountsByDayAndKind(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	d1 := time.Date(2026, 10, 20, 23, 30, 0, 0, time.UTC)
	d2 := time.Date(2026, 10, 21, 0, 30, 0, 0, time.UTC)
	ch := func(tool, target, mem, after string, at time.Time) Change {
		return Change{Dreamer: "d", Target: target, InvocationID: "i", Tool: tool, MemoryID: mem, Before: "b", After: after, At: at}
	}
	if err := s.RecordChanges(ctx, []Change{
		// a merge: survivor rewrite (not counted) plus two absorbed
		ch("merge_memories", "a1", "m1", "new", d1), ch("merge_memories", "a1", "m2", "", d1), ch("merge_memories", "a1", "m3", "", d1),
		ch("update_memory", "a1", "m4", "x", d1),
		ch("delete_memories", "a1", "m5", "", d2),
		ch("update_memory", "a2", "m6", "x", d2),
		ch("other_tool", "a2", "m7", "", d2),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.ChangeCounts(ctx, d1.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []ChangeCount{
		{"2026-10-20", "a1", "merge_memories", 2},
		{"2026-10-20", "a1", "update_memory", 1},
		{"2026-10-21", "a1", "delete_memories", 1},
		{"2026-10-21", "a2", "update_memory", 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got, _ := s.ChangeCounts(ctx, d2); len(got) != 2 {
		t.Errorf("since is not honoured: %+v", got)
	}
}

func TestCountsOlderThan90DaysArePruned(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.RecordMemoryCount(ctx, "a1", base.AddDate(0, 0, -100), 5, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMemoryCount(ctx, "a1", base.AddDate(0, 0, -10), 7, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMemoryCount(ctx, "a1", base, 9, 3); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneMemoryCounts(ctx, base); err != nil {
		t.Fatal(err)
	}
	got, err := s.MemoryCounts(ctx, "a1", base.AddDate(-1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	want := []CountPoint{{base.AddDate(0, 0, -10), 7, 2}, {base, 9, 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if other, _ := s.MemoryCounts(ctx, "a2", base.AddDate(-1, 0, 0)); len(other) != 0 {
		t.Errorf("another agent's counts leaked: %+v", other)
	}
}

func TestMemoryCountEndsAndLatestTimes(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if f, l, err := s.MemoryCountEnds(ctx, "a1", time.Unix(0, 0)); err != nil || f != nil || l != nil {
		t.Fatalf("empty = %v %v %v", f, l, err)
	}
	if err := s.RecordMemoryCount(ctx, "a1", base, 5, 1); err != nil {
		t.Fatal(err)
	}
	f, l, _ := s.MemoryCountEnds(ctx, "a1", time.Unix(0, 0))
	if f == nil || l == nil || f.N != 5 || l.N != 5 {
		t.Fatalf("single = %v %v", f, l)
	}
	if err := s.RecordMemoryCount(ctx, "a1", base.Add(time.Hour), 8, 2); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordMemoryCount(ctx, "a2", base.Add(2*time.Hour), 1, 0); err != nil {
		t.Fatal(err)
	}
	f, l, _ = s.MemoryCountEnds(ctx, "a1", time.Unix(0, 0))
	if f.N != 5 || l.N != 8 {
		t.Fatalf("ends = %v %v", f, l)
	}
	if f, _, _ = s.MemoryCountEnds(ctx, "a1", base.Add(time.Minute)); f.N != 8 {
		t.Errorf("since not honoured: %v", f)
	}
	lt, err := s.LatestCountTimes(ctx)
	if err != nil || !lt["a1"].Equal(base.Add(time.Hour)) || !lt["a2"].Equal(base.Add(2*time.Hour)) {
		t.Fatalf("latest = %v %v", lt, err)
	}
}

func TestRecalledSinceCountsDistinctRecentMemories(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if err := s.RecordRecalls(ctx, []Recall{{Agent: "a1", MemoryID: "m1", At: base}, {Agent: "a1", MemoryID: "m2", At: base.AddDate(0, 0, -45)}, {Agent: "a2", MemoryID: "m3", At: base}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRecalls(ctx, []Recall{{Agent: "a1", MemoryID: "m1", At: base.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	n, err := s.RecalledSince(ctx, "a1", []string{"m1", "m2", "m3", "m4"}, base.AddDate(0, 0, -30))
	if err != nil || n != 1 {
		t.Fatalf("n = %d, err %v; want 1", n, err)
	}
	if n, _ := s.RecalledSince(ctx, "a1", nil, base); n != 0 {
		t.Errorf("no ids = %d", n)
	}
}
