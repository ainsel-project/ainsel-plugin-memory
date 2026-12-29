package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	_ "modernc.org/sqlite"
)

// idMem0 is a mem0 that keeps memories by id and serves GET/PUT/DELETE on one memory and
// GET on the list, which is all the dream tools use. It writes down every mutation, because
// "no mem0 write happened" is what most of these tests are about.
type idMem0 struct {
	srv *httptest.Server

	mu     sync.Mutex
	store  map[string]mem0.Memory
	writes []string // "PUT m-1", "DELETE m-2"
	// failDelete makes DELETE of this id answer 500.
	failDelete string
	// alias maps another spelling of an id to the canonical one, as a vector store that
	// folds the case of a UUID would: GET/PUT/DELETE of the alias act on the canonical memory.
	alias map[string]string
}

func newIDMem0(t *testing.T, ms ...mem0.Memory) *idMem0 {
	f := &idMem0{store: map[string]mem0.Memory{}}
	for _, m := range ms {
		f.store[m.ID] = m
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/memories" && r.Method == http.MethodGet {
			var out []mem0.Memory
			for _, m := range f.store {
				if m.UserID == r.URL.Query().Get("user_id") {
					out = append(out, m)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/memories/")
		if canon, ok := f.alias[id]; ok {
			id = canon
		}
		m, ok := f.store[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(m)
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			var body struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(raw, &body)
			m.Memory = body.Text
			f.store[id] = m
			f.writes = append(f.writes, "PUT "+id)
			_ = json.NewEncoder(w).Encode(m)
		case http.MethodDelete:
			if id == f.failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			delete(f.store, id)
			f.writes = append(f.writes, "DELETE "+id)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "ok"})
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *idMem0) client() *mem0.Client { return mem0.New(f.srv.URL, "", nil) }

func (f *idMem0) mutations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...)
}

func (f *idMem0) text(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.store[id].Memory
}

// personaReader adapts the hub fake to what the tools ask, with a credential of its own.
type personaReader struct{ hub hubapi.Hub }

func (p personaReader) PersonaOf(ctx context.Context, id string) (string, string, error) {
	return p.hub.PersonaOf(ctx, "background", id)
}

// callerAs answers with the given agent, in invocation inv-1.
func callerAs(agent string) fakeResolver {
	return fakeResolver{caller: hub.Caller{PluginID: "memory", Kind: "agent", Sub: "agent:" + agent, InvocationID: "inv-1"}, ok: true}
}

// dreamRig is the endpoint with a dreamer a-dreamer bound to a-target.
type dreamRig struct {
	url   string
	mem   *idMem0
	log   *activity.Store
	binds *dream.Store
	dir   string
}

// memoriesOf makes n memories for an agent, m-<agent>-<i>, created a minute apart.
func memoriesOf(agent string, n int) []mem0.Memory {
	base := time.Now().Add(-time.Duration(n) * time.Hour).UTC()
	var out []mem0.Memory
	for i := 0; i < n; i++ {
		at := base.Add(time.Duration(i) * time.Minute)
		out = append(out, mem0.Memory{ID: fmt.Sprintf("%s-%d", agent, i), Memory: fmt.Sprintf("fact %d", i), UserID: agent, CreatedAt: &at})
	}
	return out
}

func newDreamRig(t *testing.T, caller string, ms ...mem0.Memory) *dreamRig {
	t.Helper()
	dir := t.TempDir()
	log, err := activity.Open(dir)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	t.Cleanup(func() { _ = log.Close() })
	binds, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("open binds: %v", err)
	}
	t.Cleanup(func() { _ = binds.Close() })
	if err := binds.Bind(context.Background(), dream.Binding{Dreamer: "a-dreamer", Target: "a-target", GroupID: "g-1"}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	mem := newIDMem0(t, ms...)
	srv := httptest.NewServer(NewHandler("0.1.0", callerAs(caller), mem.client(), log, nil, binds,
		personaReader{&hubapi.Fake{Personas: map[string]hubapi.Persona{"a-target": {Name: "Refiner", Text: "Be terse."}}}}, nil))
	t.Cleanup(srv.Close)
	return &dreamRig{url: srv.URL, mem: mem, log: log, binds: binds, dir: dir}
}

// asDreamer is the common rig: the caller is the bound dreamer, with a-other owning one memory.
func asDreamer(t *testing.T, n int) *dreamRig {
	other := mem0.Memory{ID: "other-1", Memory: "not yours", UserID: "a-other"}
	return newDreamRig(t, "a-dreamer", append(memoriesOf("a-target", n), other)...)
}

func (r *dreamRig) call(t *testing.T, tool string, args map[string]any) json.RawMessage {
	t.Helper()
	return callTool(t, r.url, 1, tool, args)
}

func (r *dreamRig) recall(t *testing.T, id string, at time.Time) {
	t.Helper()
	if err := r.log.RecordRecalls(context.Background(), []activity.Recall{{Agent: "a-target", MemoryID: id, At: at}}); err != nil {
		t.Fatalf("record recall: %v", err)
	}
}

func (r *dreamRig) forgotten(t *testing.T, n int, at time.Time) {
	t.Helper()
	var cs []activity.Change
	for i := 0; i < n; i++ {
		cs = append(cs, activity.Change{Dreamer: "a-dreamer", Target: "a-target", Tool: "delete_memories", MemoryID: fmt.Sprintf("gone-%d", i), Reason: "wrong", At: at})
	}
	if err := r.log.RecordChanges(context.Background(), cs); err != nil {
		t.Fatalf("record changes: %v", err)
	}
}

func (r *dreamRig) changes(t *testing.T) []activity.Change {
	t.Helper()
	cs, err := r.log.ChangesByInvocation(context.Background(), "inv-1")
	if err != nil {
		t.Fatalf("read changes: %v", err)
	}
	return cs
}

func TestDreamToolsRefuseAnUnboundAgent(t *testing.T) {
	r := newDreamRig(t, "a-target", memoriesOf("a-target", 3)...)

	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-0"}, "reason": "wrong"}))
	if got != "tool not available for this caller" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
	if es := rows(t, r.log, "a-target"); len(es) != 1 || es[0].Tool != "delete_memories" || es[0].OK {
		t.Errorf("activity rows = %+v, want one failed delete_memories row under the caller", es)
	}
}

func TestDreamToolsRefuseAnotherAgentsMemory(t *testing.T) {
	r := asDreamer(t, 3)

	got := toolErrorText(t, r.call(t, "update_memory", map[string]any{"id": "other-1", "text": "mine now", "reason": "x"}))
	if got != "memory other-1 is not this dream's to change" {
		t.Errorf("refusal = %q", got)
	}
	// One owned and one foreign id: the owned one must not be touched either.
	toolErrorText(t, r.call(t, "merge_memories", map[string]any{
		"survivor_id": "a-target-0", "absorbed_ids": []any{"other-1"}, "text": "t", "reason": "x"}))
	toolErrorText(t, r.call(t, "update_memory", map[string]any{"id": "..", "text": "t", "reason": "x"}))
	toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-0", "other-1"}, "reason": "x"}))
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
	// Each refusal is a failed row under the dreamer, so the probing stays visible.
	var failed int
	for _, e := range rows(t, r.log, "a-dreamer") {
		if !e.OK {
			failed++
		}
	}
	if failed != 4 {
		t.Errorf("failed activity rows = %d, want 4, one per refused call", failed)
	}
}

func TestListDreamMemoriesPagesWithRecallStats(t *testing.T) {
	r := asDreamer(t, 5)
	r.recall(t, "a-target-1", time.Now().Add(-time.Hour))
	r.recall(t, "a-target-1", time.Now().Add(-2*time.Hour))

	var page struct {
		Total    int `json:"total"`
		Memories []struct {
			ID      string `json:"id"`
			Recalls int    `json:"recalls"`
		} `json:"memories"`
	}
	if err := json.Unmarshal([]byte(textContent(t, r.call(t, "list_dream_memories", map[string]any{"offset": 1, "limit": 2}))), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 5 || len(page.Memories) != 2 || page.Memories[0].ID != "a-target-1" || page.Memories[1].ID != "a-target-2" {
		t.Fatalf("page = %+v, want total 5 and a-target-1, a-target-2 (oldest first)", page)
	}
	if page.Memories[0].Recalls != 2 || page.Memories[1].Recalls != 0 {
		t.Errorf("recalls = %d, %d; want 2, 0", page.Memories[0].Recalls, page.Memories[1].Recalls)
	}
}

func TestGetDreamContextReportsCapAndYoungHistory(t *testing.T) {
	r := asDreamer(t, 40)
	raw, err := sql.Open("sqlite", filepath.Join(r.dir, "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Exec(`UPDATE meta SET value = ? WHERE key = 'recall_tracking_since'`,
		time.Now().Add(-24*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	r.forgotten(t, 1, time.Now().Add(-time.Hour))

	var got struct {
		Target      string `json:"target"`
		Persona     struct{ Name, Text string }
		Count       int  `json:"memoryCount"`
		Cap         int  `json:"forgetCapToday"`
		Done        int  `json:"forgottenToday"`
		Days        int  `json:"recallWindowDays"`
		Young       bool `json:"historyYoung"`
		PersonaGone bool `json:"personaUnavailable"`
	}
	if err := json.Unmarshal([]byte(textContent(t, r.call(t, "get_dream_context", nil))), &got); err != nil {
		t.Fatal(err)
	}
	if got.Target != "a-target" || got.Count != 40 || got.Cap != 2 || got.Done != 1 || got.Days != 30 || !got.Young {
		t.Errorf("context = %+v", got)
	}
	if got.Persona.Name != "Refiner" || got.Persona.Text != "Be terse." || got.PersonaGone {
		t.Errorf("persona = %+v, want the fake hub's", got.Persona)
	}
}

func TestDeleteRefusesARecentlyRecalledMemory(t *testing.T) {
	r := asDreamer(t, 40)
	r.recall(t, "a-target-3", time.Now().Add(-10*24*time.Hour))

	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-2", "a-target-3"}, "reason": "wrong"}))
	if !strings.Contains(got, "a-target-3") || strings.Contains(got, "a-target-2") {
		t.Errorf("refusal = %q, want it to name only a-target-3", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}

	// Recalled 40 days ago is outside the window.
	r.recall(t, "a-target-4", time.Now().Add(-40*24*time.Hour))
	textContent(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-4"}, "reason": "wrong"}))
}

func TestDeleteRefusesWholeBatchOverCap(t *testing.T) {
	r := asDreamer(t, 40) // cap 2
	r.forgotten(t, 1, time.Now().Add(-time.Hour))

	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-1", "a-target-2"}, "reason": "wrong"}))
	if got != "forget cap reached: 1 of 2 left today" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}

	// A forget older than 24 h no longer counts.
	r2 := asDreamer(t, 40)
	r2.forgotten(t, 2, time.Now().Add(-25*time.Hour))
	textContent(t, r2.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-1", "a-target-2"}, "reason": "wrong"}))
}

func TestDeleteSmallStoreAllowsOne(t *testing.T) {
	r := asDreamer(t, 3)

	toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-0", "a-target-1"}, "reason": "wrong"}))
	textContent(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-0"}, "reason": "wrong"}))
	if w := r.mem.mutations(); len(w) != 1 || w[0] != "DELETE a-target-0" {
		t.Errorf("writes = %v, want one delete", w)
	}
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Tool != "delete_memories" || cs[0].Before != "fact 0" || cs[0].After != "" || cs[0].Dreamer != "a-dreamer" {
		t.Errorf("changes = %+v", cs)
	}
	// The allowed one used up today's single forget, as counted from the rows it wrote.
	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-1"}, "reason": "wrong"}))
	if got != "forget cap reached: 0 of 1 left today" {
		t.Errorf("second delete refusal = %q", got)
	}
}

func TestParallelDeletesCannotPassTheCap(t *testing.T) {
	r := asDreamer(t, 3) // cap 1
	var wg sync.WaitGroup
	for _, id := range []string{"a-target-0", "a-target-1", "a-target-2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.call(t, "delete_memories", map[string]any{"ids": []any{id}, "reason": "wrong"})
		}()
	}
	wg.Wait()
	if w := r.mem.mutations(); len(w) != 1 {
		t.Errorf("mem0 saw %v, want exactly one DELETE", w)
	}
}

func TestMergeRefusesTooManyAbsorbed(t *testing.T) {
	r := asDreamer(t, 20)
	var ids []any
	for i := 1; i <= 11; i++ {
		ids = append(ids, fmt.Sprintf("a-target-%d", i))
	}
	got := toolErrorText(t, r.call(t, "merge_memories", map[string]any{"survivor_id": "a-target-0", "absorbed_ids": ids, "text": "c", "reason": "same"}))
	if !strings.Contains(got, "at most 10") {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
	textContent(t, r.call(t, "merge_memories", map[string]any{"survivor_id": "a-target-0", "absorbed_ids": ids[:10], "text": "c", "reason": "same"}))
}

type failingPersonas struct{}

func (failingPersonas) PersonaOf(context.Context, string) (string, string, error) {
	return "", "", fmt.Errorf("hub down")
}

func TestGetDreamContextSurvivesAFailedPersonaRead(t *testing.T) {
	r := asDreamer(t, 3)
	srv := httptest.NewServer(NewHandler("0.1.0", callerAs("a-dreamer"), r.mem.client(), r.log, nil, r.binds, failingPersonas{}, nil))
	t.Cleanup(srv.Close)
	var got struct {
		Persona     struct{ Name, Text string }
		Unavailable bool `json:"personaUnavailable"`
	}
	if err := json.Unmarshal([]byte(textContent(t, callTool(t, srv.URL, 1, "get_dream_context", nil))), &got); err != nil {
		t.Fatal(err)
	}
	if !got.Unavailable || got.Persona.Text != "" {
		t.Errorf("context = %+v, want empty persona and personaUnavailable", got)
	}
}

func TestMergeUpdatesSurvivorDeletesAbsorbedAndIgnoresCap(t *testing.T) {
	r := asDreamer(t, 40)
	r.forgotten(t, 2, time.Now().Add(-time.Hour)) // cap reached
	r.recall(t, "a-target-2", time.Now().Add(-24*time.Hour))

	textContent(t, r.call(t, "merge_memories", map[string]any{
		"survivor_id": "a-target-1", "absorbed_ids": []any{"a-target-2", "a-target-3"}, "text": "combined", "reason": "same fact"}))

	if r.mem.text("a-target-1") != "combined" {
		t.Errorf("survivor text = %q", r.mem.text("a-target-1"))
	}
	if w := r.mem.mutations(); len(w) != 3 || w[0] != "PUT a-target-1" || w[1] != "DELETE a-target-2" || w[2] != "DELETE a-target-3" {
		t.Errorf("writes = %v", w)
	}
	cs := r.changes(t)
	if len(cs) != 3 {
		t.Fatalf("changes = %+v, want 3", cs)
	}
	for _, c := range cs {
		if c.Tool != "merge_memories" || c.Reason != "same fact" || c.Dreamer != "a-dreamer" || c.Target != "a-target" {
			t.Errorf("change = %+v", c)
		}
	}
	byID := map[string]activity.Change{}
	for _, c := range cs {
		byID[c.MemoryID] = c
	}
	if c := byID["a-target-1"]; c.Before != "fact 1" || c.After != "combined" {
		t.Errorf("survivor row = %+v", c)
	}
	if c := byID["a-target-2"]; c.Before != "fact 2" || c.After != "" {
		t.Errorf("absorbed row = %+v", c)
	}
	// Merges do not count toward the forget cap (only the 2 seeded deletes do).
	if n, _ := r.log.ForgottenSince(context.Background(), "a-target", time.Now().Add(-24*time.Hour)); n != 2 {
		t.Errorf("forgotten = %d, want 2", n)
	}
}

func TestMergeReportsAPartialAbsorb(t *testing.T) {
	r := asDreamer(t, 5)
	r.mem.failDelete = "a-target-3"

	got := toolErrorText(t, r.call(t, "merge_memories", map[string]any{
		"survivor_id": "a-target-0", "absorbed_ids": []any{"a-target-2", "a-target-3", "a-target-4"}, "text": "c", "reason": "same"}))
	if !strings.Contains(got, "absorbed: a-target-2") || !strings.Contains(got, "not absorbed: a-target-3, a-target-4") {
		t.Errorf("report = %q", got)
	}
	if cs := r.changes(t); len(cs) != 2 {
		t.Errorf("changes = %+v, want the survivor and the one absorbed so far", cs)
	}
}

func TestMergeRefusesSurvivorAmongAbsorbedAndDuplicates(t *testing.T) {
	r := asDreamer(t, 5)
	for _, absorbed := range [][]any{{"a-target-0"}, {"a-target-1", "a-target-1"}} {
		toolErrorText(t, r.call(t, "merge_memories", map[string]any{
			"survivor_id": "a-target-0", "absorbed_ids": absorbed, "text": "c", "reason": "same"}))
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestDreamChangesRequireReason(t *testing.T) {
	r := asDreamer(t, 40)
	for tool, args := range map[string]map[string]any{
		"update_memory":   {"id": "a-target-0", "text": "new"},
		"merge_memories":  {"survivor_id": "a-target-0", "absorbed_ids": []any{"a-target-1"}, "text": "new", "reason": "  "},
		"delete_memories": {"ids": []any{"a-target-0"}},
	} {
		if got := toolErrorText(t, r.call(t, tool, args)); !strings.Contains(got, "reason") {
			t.Errorf("%s refusal = %q, want one naming reason", tool, got)
		}
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestUnbindTakesEffectOnNextCall(t *testing.T) {
	r := asDreamer(t, 3)
	textContent(t, r.call(t, "get_dream_context", nil))

	if err := r.binds.Unbind(context.Background(), "a-dreamer"); err != nil {
		t.Fatal(err)
	}
	if got := toolErrorText(t, r.call(t, "get_dream_context", nil)); got != "tool not available for this caller" {
		t.Errorf("after unbind: %q", got)
	}
}

func TestUpdateMemoryRecordsTheBeforeText(t *testing.T) {
	r := asDreamer(t, 3)
	textContent(t, r.call(t, "update_memory", map[string]any{"id": "a-target-1", "text": "sharper", "reason": "vague"}))

	if cs := r.changes(t); len(cs) != 1 || cs[0].Tool != "update_memory" || cs[0].Before != "fact 1" || cs[0].After != "sharper" {
		t.Errorf("changes = %+v", cs)
	}
	if es := rows(t, r.log, "a-dreamer"); len(es) != 1 || es[0].Tool != "update_memory" || !es[0].OK {
		t.Errorf("activity rows = %+v, want the call's normal row", es)
	}
}

func TestGetDreamContextWithoutAPersonaReaderHasEmptyPersona(t *testing.T) {
	r := asDreamer(t, 3)
	srv := httptest.NewServer(NewHandler("0.1.0", callerAs("a-dreamer"), r.mem.client(), r.log, nil, r.binds, nil, nil))
	t.Cleanup(srv.Close)

	var got struct {
		Persona     struct{ Name, Text string }
		Unavailable bool `json:"personaUnavailable"`
	}
	if err := json.Unmarshal([]byte(textContent(t, callTool(t, srv.URL, 1, "get_dream_context", nil))), &got); err != nil {
		t.Fatal(err)
	}
	if got.Persona.Name != "" || got.Persona.Text != "" || !got.Unavailable {
		t.Errorf("persona = %+v unavailable=%v, want empty and unavailable", got.Persona, got.Unavailable)
	}
}

// aliasRig is a dreamer rig whose mem0 also answers "A-TARGET-0" as a-target-0, the way a
// vector store folding UUID case would.
func aliasRig(t *testing.T) *dreamRig {
	r := asDreamer(t, 40)
	r.mem.alias = map[string]string{"A-TARGET-0": "a-target-0"}
	return r
}

func TestDeleteRefusesAnAliasOfARecentlyRecalledMemory(t *testing.T) {
	r := aliasRig(t)
	r.recall(t, "a-target-0", time.Now().Add(-time.Hour))

	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"A-TARGET-0"}, "reason": "wrong"}))
	if !strings.Contains(got, "recalled within the last 30 days") || !strings.Contains(got, "a-target-0") {
		t.Errorf("refusal = %q, want the recall protection naming the canonical id", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestMergeRefusesAnAliasOfTheSurvivorAsAbsorbed(t *testing.T) {
	r := aliasRig(t)

	got := toolErrorText(t, r.call(t, "merge_memories", map[string]any{
		"survivor_id": "a-target-0", "absorbed_ids": []any{"A-TARGET-0"}, "text": "t", "reason": "x"}))
	if got != "survivor_id and absorbed_ids must be distinct memories" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestDeleteRefusesTwoSpellingsOfOneID(t *testing.T) {
	r := aliasRig(t)
	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-0", "A-TARGET-0"}, "reason": "wrong"}))
	if got != "ids must be distinct memories" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestChangeRowsCarryTheCanonicalID(t *testing.T) {
	r := aliasRig(t)
	textContent(t, r.call(t, "update_memory", map[string]any{"id": "A-TARGET-0", "text": "sharper", "reason": "x"}))
	textContent(t, r.call(t, "merge_memories", map[string]any{
		"survivor_id": "A-TARGET-0", "absorbed_ids": []any{"a-target-1"}, "text": "t", "reason": "x"}))
	for _, c := range r.changes(t) {
		if c.MemoryID != "a-target-0" && c.MemoryID != "a-target-1" {
			t.Errorf("change row id = %q, want a canonical id", c.MemoryID)
		}
	}
	if w := r.mem.mutations(); len(w) != 3 || w[0] != "PUT a-target-0" || w[1] != "PUT a-target-0" || w[2] != "DELETE a-target-1" {
		t.Errorf("writes = %v", w)
	}
}

func TestDeleteCapCountsAnotherDreamersForgets(t *testing.T) {
	r := asDreamer(t, 40) // cap 2
	if err := r.log.RecordChanges(context.Background(), []activity.Change{
		{Dreamer: "a-previous", Target: "a-target", Tool: "delete_memories", MemoryID: "gone-0", Reason: "wrong", At: time.Now().Add(-time.Hour)},
		{Dreamer: "a-previous", Target: "a-target", Tool: "delete_memories", MemoryID: "gone-1", Reason: "wrong", At: time.Now().Add(-time.Hour)},
	}); err != nil {
		t.Fatal(err)
	}
	got := toolErrorText(t, r.call(t, "delete_memories", map[string]any{"ids": []any{"a-target-1"}, "reason": "wrong"}))
	if got != "forget cap reached: 0 of 2 left today" {
		t.Errorf("refusal = %q", got)
	}
}

func TestListDreamMemoriesHugeOffsetIsAnEmptyPage(t *testing.T) {
	r := asDreamer(t, 3)
	for _, off := range []any{int64(math.MaxInt64), float64(math.MaxInt64), -5} {
		out := r.call(t, "list_dream_memories", map[string]any{"offset": off})
		var page struct {
			Total    int               `json:"total"`
			Memories []json.RawMessage `json:"memories"`
		}
		if err := json.Unmarshal([]byte(textContent(t, out)), &page); err != nil {
			t.Fatalf("offset %v: %v", off, err)
		}
		if off == any(-5) {
			continue
		}
		if page.Total != 3 || len(page.Memories) != 0 {
			t.Errorf("offset %v: total %d, %d memories, want 3 and an empty page", off, page.Total, len(page.Memories))
		}
	}
}

func TestDreamerIsRefusedAgentMemoryTools(t *testing.T) {
	r := asDreamer(t, 3)

	got := toolErrorText(t, r.call(t, "add_memory", map[string]any{"content": "mine"}))
	if got != "dreamers do not keep memories of their own" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
	if es := rows(t, r.log, "a-dreamer"); len(es) != 1 || es[0].Tool != "add_memory" || es[0].OK {
		t.Errorf("activity rows = %+v, want one failed add_memory row", es)
	}
	textContent(t, r.call(t, "get_dream_context", nil))
}

func TestDreamToolsRefuseAnExcludedTarget(t *testing.T) {
	r := asDreamer(t, 3)
	srv := httptest.NewServer(NewHandler("0.1.0", callerAs("a-dreamer"), r.mem.client(), r.log, nil, r.binds, nil,
		fakeExclusions{excluded: map[string]bool{"a-target": true}}))
	t.Cleanup(srv.Close)

	got := toolErrorText(t, callTool(t, srv.URL, 1, "get_dream_context", nil))
	if got != "this agent's memory is excluded from dreaming" {
		t.Errorf("refusal = %q", got)
	}
	if es := rows(t, r.log, "a-dreamer"); len(es) != 1 || es[0].OK {
		t.Errorf("activity rows = %+v, want one failed row", es)
	}
}

func TestDreamerMidTeardownIsRefusedAgentMemoryTools(t *testing.T) {
	r := asDreamer(t, 3)
	if err := r.binds.SetStatus(context.Background(), "a-dreamer", time.Now(), dream.DisablingDrift); err != nil {
		t.Fatal(err)
	}

	got := toolErrorText(t, r.call(t, "add_memory", map[string]any{"content": "mine"}))
	if got != "dreamers do not keep memories of their own" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
}

func TestBindingReadErrorFailsClosedForAgentMemoryTools(t *testing.T) {
	r := asDreamer(t, 3)
	if err := r.binds.Close(); err != nil {
		t.Fatal(err)
	}

	got := toolErrorText(t, r.call(t, "list_memories", nil))
	if got != "dream bindings unavailable" {
		t.Errorf("refusal = %q", got)
	}
	if w := r.mem.mutations(); len(w) != 0 {
		t.Errorf("mem0 saw writes %v, want none", w)
	}
	if es := rows(t, r.log, "a-dreamer"); len(es) != 1 || es[0].OK {
		t.Errorf("activity rows = %+v, want one failed row", es)
	}
}
