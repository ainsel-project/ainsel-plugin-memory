package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
)

const testKey = "sk-super-secret-key-123"

type seenRequest struct {
	method, path, auth string
	body               map[string]any
	raw                string
}

// dreamerHub is an httptest hub answering every call with status and body, recording
// what it was asked.
func dreamerHub(t *testing.T, status int, reply string) (*HTTPHub, *[]seenRequest) {
	t.Helper()
	var seen []seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s := seenRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), raw: string(raw)}
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &s.body)
		}
		seen = append(seen, s)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return NewHub(hubpkg.NewClient(srv.URL)), &seen
}

func dreamer(provider string) DreamerAgent {
	return DreamerAgent{
		Name: "dreamer-a", DisplayName: "Dreamer A", GroupID: "g1", ImageID: "img1",
		PersonaText: "You dream.", Provider: provider, Model: "m1",
		Skills: []string{"memory-dreaming"}, EnabledTools: []string{"t1", "t2"},
		APIKey: testKey, CustomURL: "https://llm.example/v1",
	}
}

func TestCreateAgentBody(t *testing.T) {
	h, seen := dreamerHub(t, 201, `{"id":"agent-42"}`)
	id, err := h.CreateAgent(context.Background(), "cred", dreamer("anthropic"))
	if err != nil || id != "agent-42" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	r := (*seen)[0]
	if r.method != "POST" || r.path != "/api/v1/agents" || r.auth != "Bearer cred" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	b := r.body
	if b["managedBy"] != "plugin-memory" || b["groupId"] != "g1" || b["name"] != "Dreamer A" {
		t.Fatalf("body = %v", b)
	}
	if b["persona"].(map[string]any)["text"] != "You dream." {
		t.Fatalf("persona = %v", b["persona"])
	}
	if ref := b["imageRef"].(map[string]any); ref["name"] != "img1" {
		t.Fatalf("imageRef = %v", ref)
	}
	llm := b["llm"].(map[string]any)
	if llm["provider"] != "anthropic" || llm["model"] != "m1" {
		t.Fatalf("llm = %v", llm)
	}
	if sk := b["skills"].([]any); len(sk) != 1 || sk[0] != "memory-dreaming" {
		t.Fatalf("skills = %v", sk)
	}
	if et := b["enabledTools"].([]any); len(et) != 2 || et[0] != "t1" {
		t.Fatalf("enabledTools = %v", et)
	}
}

func TestCreateAgentKeyInRightBlock(t *testing.T) {
	cases := map[string]string{
		"ollama-cloud": "ollamaCloud", "opencode": "openCode", "alibaba-cloud": "alibabaCloud",
		"openai": "openAI", "anthropic": "anthropic", "google": "google", "custom": "customProvider",
	}
	blocks := []string{"ollamaCloud", "openCode", "alibabaCloud", "openAI", "anthropic", "google", "customProvider"}
	for provider, block := range cases {
		h, seen := dreamerHub(t, 201, `{"id":"a"}`)
		if _, err := h.CreateAgent(context.Background(), "c", dreamer(provider)); err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		b := (*seen)[0].body
		for _, other := range blocks {
			_, has := b[other]
			if has != (other == block) {
				t.Errorf("%s: block %s present=%v", provider, other, has)
			}
		}
		got := b[block].(map[string]any)
		if got["apiKey"] != testKey {
			t.Errorf("%s: apiKey = %v", provider, got["apiKey"])
		}
		if provider == "custom" && got["url"] != "https://llm.example/v1" {
			t.Errorf("custom url = %v", got["url"])
		}
	}
}

func TestCreateAgentUnknownProviderNoHubCall(t *testing.T) {
	h, seen := dreamerHub(t, 201, `{"id":"a"}`)
	_, err := h.CreateAgent(context.Background(), "c", dreamer("nope"))
	if !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("err = %v", err)
	}
	if len(*seen) != 0 {
		t.Fatalf("hub was called: %v", *seen)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("error leaks the key")
	}
}

func TestCreateAgentErrorDoesNotLeakKey(t *testing.T) {
	// A hub that echoes the request body in its error must not get it into ours.
	h, _ := dreamerHub(t, 500, `{"error":"bad apiKey `+testKey+`"}`)
	_, err := h.CreateAgent(context.Background(), "c", dreamer("openai"))
	if err == nil || strings.Contains(err.Error(), testKey) {
		t.Fatalf("err = %v", err)
	}
	var st *hubpkg.StatusError
	if !errors.As(err, &st) || st.Code != 500 {
		t.Fatalf("status not preserved: %v", err)
	}
}

func TestCreateAgentNoID(t *testing.T) {
	h, _ := dreamerHub(t, 201, `{}`)
	if _, err := h.CreateAgent(context.Background(), "c", dreamer("openai")); err == nil {
		t.Fatal("want error for an answer without an id")
	}
}

func TestDreamerAgentLogValueOmitsKey(t *testing.T) {
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("creating", "agent", dreamer("openai"))
	out := buf.String()
	if strings.Contains(out, testKey) {
		t.Fatalf("log leaks key: %s", out)
	}
	if !strings.Contains(out, "dreamer-a") || !strings.Contains(out, "openai") {
		t.Fatalf("log lost fields: %s", out)
	}
}

func TestDreamerAgentNeverPrintsKey(t *testing.T) {
	a := dreamer("openai")
	out := fmt.Sprintf("%v %+v %#v %s", a, a, a, a)
	if strings.Contains(out, testKey) {
		t.Fatalf("fmt leaks key: %s", out)
	}
	err := fmt.Errorf("wrapped: %v", a)
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("error leaks key")
	}
	wrapper := struct {
		Agent DreamerAgent `json:"agent"`
		Ptr   *DreamerAgent
	}{a, &a}
	raw, err := json.Marshal(wrapper)
	if err != nil || strings.Contains(string(raw), testKey) {
		t.Fatalf("json leaks key: %s %v", raw, err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "w", wrapper)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "w", wrapper)
	if strings.Contains(buf.String(), testKey) {
		t.Fatalf("slog nested leaks key: %s", buf.String())
	}
}

func TestDeleteAgent(t *testing.T) {
	h, seen := dreamerHub(t, 204, ``)
	if err := h.DeleteAgent(context.Background(), "c", "agent-42"); err != nil {
		t.Fatal(err)
	}
	if r := (*seen)[0]; r.method != "DELETE" || r.path != "/api/v1/agents/agent-42" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	h, _ = dreamerHub(t, 404, ``)
	if err := h.DeleteAgent(context.Background(), "c", "x"); err != nil {
		t.Fatalf("404 must be success: %v", err)
	}
	h, _ = dreamerHub(t, 403, ``)
	if err := h.DeleteAgent(context.Background(), "c", "x"); !IsRefusal(err) {
		t.Fatalf("403 must surface: %v", err)
	}
}

func TestCreateCronTrigger(t *testing.T) {
	h, seen := dreamerHub(t, 201, `{"id":"cron-7"}`)
	id, err := h.CreateCronTrigger(context.Background(), "c", CronTrigger{
		Name: "Nightly dream", GroupID: "g1", AgentRef: "agent-42", Schedule: "0 3 * * *", Prompt: "dream", Enabled: true,
	})
	if err != nil || id != "cron-7" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	r := (*seen)[0]
	if r.method != "POST" || r.path != "/api/v1/cron-triggers" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	b := r.body
	if b["name"] != "Nightly dream" || b["groupId"] != "g1" || b["agentRef"] != "agent-42" ||
		b["schedule"] != "0 3 * * *" || b["prompt"] != "dream" || b["enabled"] != true {
		t.Fatalf("body = %v", b)
	}
}

func TestDeleteCronTrigger(t *testing.T) {
	h, seen := dreamerHub(t, 204, ``)
	if err := h.DeleteCronTrigger(context.Background(), "c", "cron-7"); err != nil {
		t.Fatal(err)
	}
	if r := (*seen)[0]; r.method != "DELETE" || r.path != "/api/v1/cron-triggers/cron-7" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	h, _ = dreamerHub(t, 404, ``)
	if err := h.DeleteCronTrigger(context.Background(), "c", "x"); err != nil {
		t.Fatalf("404 must be success: %v", err)
	}
	h, _ = dreamerHub(t, 403, ``)
	if err := h.DeleteCronTrigger(context.Background(), "c", "x"); !IsRefusal(err) {
		t.Fatalf("403 must surface: %v", err)
	}
}

func TestCronTriggerExists(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{"id":"cron-7"}`)
	ok, err := h.CronTriggerExists(context.Background(), "c", "cron-7")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r := (*seen)[0]; r.method != "GET" || r.path != "/api/v1/cron-triggers/cron-7" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	h, _ = dreamerHub(t, 404, ``)
	if ok, err := h.CronTriggerExists(context.Background(), "c", "x"); ok || err != nil {
		t.Fatalf("404: ok=%v err=%v", ok, err)
	}
	h, _ = dreamerHub(t, 500, ``)
	if _, err := h.CronTriggerExists(context.Background(), "c", "x"); err == nil {
		t.Fatal("500 must be an error, not a no")
	}
}

func TestAgentExists(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{"id":"a-1"}`)
	if ok, err := h.AgentExists(context.Background(), "c", "a-1"); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if r := (*seen)[0]; r.method != "GET" || r.path != "/api/v1/agents/a-1" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	h, _ = dreamerHub(t, 404, ``)
	if ok, err := h.AgentExists(context.Background(), "c", "x"); ok || err != nil {
		t.Fatalf("404: ok=%v err=%v", ok, err)
	}
	h, _ = dreamerHub(t, 500, ``)
	if _, err := h.AgentExists(context.Background(), "c", "x"); err == nil {
		t.Fatal("500 must be an error, not a no")
	}
}

func TestFakeHubDreamerCalls(t *testing.T) {
	f := &FakeHub{}
	id, err := f.CreateAgent(context.Background(), "c", dreamer("openai"))
	if err != nil || id == "" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	tid, _ := f.CreateCronTrigger(context.Background(), "c", CronTrigger{Name: "n", AgentRef: id})
	if ok, _ := f.CronTriggerExists(context.Background(), "c", tid); !ok {
		t.Fatal("trigger should exist")
	}
	_ = f.DeleteCronTrigger(context.Background(), "c", tid)
	_ = f.DeleteCronTrigger(context.Background(), "c", tid) // idempotent
	if ok, _ := f.CronTriggerExists(context.Background(), "c", tid); ok {
		t.Fatal("trigger should be gone")
	}
	if err := f.DeleteAgent(context.Background(), "c", id); err != nil {
		t.Fatal(err)
	}
	if len(f.CreatedAgents) != 1 || f.CreatedAgents[0].APIKey != "" {
		t.Fatalf("fake must not retain the key: %+v", f.CreatedAgents)
	}
}

// pagedHub answers a paged list route from items (ids), honouring page and pageSize,
// and reporting total as reportTotal (or len(items) when it is negative).
func pagedHub(t *testing.T, route string, items []string, reportTotal int) (*HTTPHub, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != route || r.Method != "GET" {
			w.WriteHeader(404)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		var page, size int
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		_, _ = fmt.Sscan(r.URL.Query().Get("pageSize"), &size)
		start, end := (page-1)*size, page*size
		if start > len(items) {
			start = len(items)
		}
		if end > len(items) {
			end = len(items)
		}
		out := []map[string]any{}
		for _, id := range items[start:end] {
			out = append(out, map[string]any{"id": id, "name": id, "groupId": "g1"})
		}
		total := reportTotal
		if total < 0 {
			total = len(items)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": out, "total": total})
	}))
	t.Cleanup(srv.Close)
	return NewHub(hubpkg.NewClient(srv.URL)), &queries
}

func TestListAgentsCompleteReportsAFullWalk(t *testing.T) {
	ids := make([]string, 250)
	for i := range ids {
		ids[i] = fmt.Sprintf("a-%d", i)
	}
	h, queries := pagedHub(t, "/api/v1/agents", ids, -1)
	got, complete, err := h.ListAgentsComplete(context.Background(), "c")
	if err != nil || !complete || len(got) != 250 {
		t.Fatalf("len=%d complete=%v err=%v", len(got), complete, err)
	}
	if len(*queries) != 2 {
		t.Fatalf("queries = %v, want two pages", *queries)
	}
}

func TestListAgentsCompleteReportsAShortWalk(t *testing.T) {
	// The hub says there are 5 but hands out 3: the walk ends on an empty page short of
	// the total, so "absent from this list" proves nothing.
	h, _ := pagedHub(t, "/api/v1/agents", []string{"a", "b", "c"}, 5)
	got, complete, err := h.ListAgentsComplete(context.Background(), "c")
	if err != nil || complete || len(got) != 3 {
		t.Fatalf("len=%d complete=%v err=%v, want incomplete", len(got), complete, err)
	}
}

func TestListCronTriggersWalksEveryPage(t *testing.T) {
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = fmt.Sprintf("cron-%d", i)
	}
	h, queries := pagedHub(t, "/api/v1/cron-triggers", ids, -1)
	got, complete, err := h.ListCronTriggers(context.Background(), "c")
	if err != nil || !complete || len(got) != 201 || got[200] != "cron-200" {
		t.Fatalf("len=%d complete=%v err=%v", len(got), complete, err)
	}
	if len(*queries) != 2 || !strings.Contains((*queries)[0], "pageSize=200") {
		t.Fatalf("queries = %v", *queries)
	}
	h, _ = pagedHub(t, "/api/v1/cron-triggers", []string{"x"}, 3)
	if _, complete, err := h.ListCronTriggers(context.Background(), "c"); err != nil || complete {
		t.Fatalf("short walk: complete=%v err=%v, want incomplete", complete, err)
	}
	h, _ = dreamerHub(t, 403, ``)
	if _, _, err := h.ListCronTriggers(context.Background(), "c"); !IsRefusal(err) {
		t.Fatalf("403 must surface: %v", err)
	}
}

func TestCreateAgentCustomWithoutURLNoHubCall(t *testing.T) {
	h, seen := dreamerHub(t, 201, `{"id":"a"}`)
	req := dreamer("custom")
	req.CustomURL = ""
	if _, err := h.CreateAgent(context.Background(), "c", req); !errors.Is(err, ErrCustomURLRequired) {
		t.Fatalf("err = %v", err)
	}
	if len(*seen) != 0 {
		t.Fatalf("hub called: %v", *seen)
	}
}

func TestListAgentsDecodesManagedBy(t *testing.T) {
	h, _ := dreamerHub(t, 200, `{"items":[{"id":"a","name":"A","groupId":"g","managedBy":"plugin-github","imageRef":{"name":"i"}},{"id":"b","name":"B"}],"total":2}`)
	got, _, err := h.ListAgentsComplete(context.Background(), "c")
	if err != nil || len(got) != 2 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if got[0].ManagedBy != "plugin-github" || got[1].ManagedBy != "" {
		t.Fatalf("managedBy = %q, %q", got[0].ManagedBy, got[1].ManagedBy)
	}
}

func TestGetImageDecodesManagedBy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"i","displayName":"I","managedBy":"plugin-github"}`))
	}))
	t.Cleanup(srv.Close)
	img, err := NewHub(hubpkg.NewClient(srv.URL)).GetImage(context.Background(), "c", "i")
	if err != nil || img.ManagedBy != "plugin-github" {
		t.Fatalf("img=%+v err=%v", img, err)
	}
}

func TestCreateCronTriggerSendsEnabledFalse(t *testing.T) {
	h, seen := dreamerHub(t, 201, `{"id":"cron-8"}`)
	if _, err := h.CreateCronTrigger(context.Background(), "c", CronTrigger{Name: "n", AgentRef: "a"}); err != nil {
		t.Fatal(err)
	}
	v, present := (*seen)[0].body["enabled"]
	if !present || v != false {
		t.Fatalf("enabled = %v (present %v), want an explicit false", v, present)
	}
}

func TestUpdateCronTriggerSendsOnlySetFields(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{}`)
	off := false
	if err := h.UpdateCronTrigger(context.Background(), "c", "cron-7", CronTriggerUpdate{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	r := (*seen)[0]
	if r.method != "PUT" || r.path != "/api/v1/cron-triggers/cron-7" || r.auth != "Bearer c" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	if len(r.body) != 1 || r.body["enabled"] != false {
		t.Fatalf("body = %v, want only enabled=false", r.body)
	}
	sched := "0 4 * * *"
	if err := h.UpdateCronTrigger(context.Background(), "c", "cron-7", CronTriggerUpdate{Schedule: &sched}); err != nil {
		t.Fatal(err)
	}
	if b := (*seen)[1].body; len(b) != 1 || b["schedule"] != sched {
		t.Fatalf("body = %v, want only the schedule", b)
	}
}

func TestUpdateDreamerLLMBody(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{}`)
	if err := h.UpdateDreamerLLM(context.Background(), "c", "agent-1", dreamer("anthropic")); err != nil {
		t.Fatal(err)
	}
	r := (*seen)[0]
	if r.method != "PUT" || r.path != "/api/v1/agents/agent-1" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	llm := r.body["llm"].(map[string]any)
	if llm["provider"] != "anthropic" || llm["model"] != "m1" || len(llm) != 2 {
		t.Fatalf("llm = %v", llm)
	}
	if blk := r.body["anthropic"].(map[string]any); blk["apiKey"] != testKey {
		t.Fatalf("anthropic block = %v", blk)
	}
	if len(r.body) != 2 {
		t.Fatalf("body has extra fields: %v", r.body)
	}
	// An empty key leaves the block out entirely; a limit is sent once set.
	d := dreamer("anthropic")
	d.MaxOutputTokens = 32768
	d.APIKey = ""
	if err := h.UpdateDreamerLLM(context.Background(), "c", "agent-1", d); err != nil {
		t.Fatal(err)
	}
	if _, ok := (*seen)[1].body["anthropic"]; ok {
		t.Fatalf("a keyless update must not carry the provider block: %v", (*seen)[1].body)
	}
	if got := (*seen)[1].body["llm"].(map[string]any)["maxOutputTokens"]; got != float64(32768) {
		t.Fatalf("maxOutputTokens = %v, want 32768", got)
	}
}

func TestUpdateDreamerLLMNeverLogsTheKey(t *testing.T) {
	h, _ := dreamerHub(t, 500, `{"error":"bad body: `+testKey+`"}`)
	err := h.UpdateDreamerLLM(context.Background(), "c", "agent-1", dreamer("anthropic"))
	if err == nil {
		t.Fatal("a 500 must fail")
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatalf("the error leaks the key: %v", err)
	}
	if err := h.UpdateDreamerLLM(context.Background(), "c", "agent-1", dreamer("nope")); !errors.Is(err, ErrUnknownProvider) {
		t.Fatalf("unknown provider = %v", err)
	}
}

func TestListInvocationsParsesStatusAndTimes(t *testing.T) {
	reply := `{"invocations":[
	  {"id":"i1","eventId":"evt-1","status":"success","startTime":"2026-11-21T03:00:00Z","endTime":"2026-11-21T03:05:00Z"},
	  {"id":"i2","status":"running","startTime":"2026-11-21T04:00:00Z"}],"total":2}`
	h, seen := dreamerHub(t, 200, reply)
	since := time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC)
	got, err := h.ListInvocations(context.Background(), "c", "agent-1", since)
	if err != nil {
		t.Fatal(err)
	}
	r := (*seen)[0]
	if r.method != "GET" || r.path != "/api/v1/invocations" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	if len(got) != 2 || got[0].ID != "i1" || got[0].EventID != "evt-1" || got[0].Status != "success" || !got[0].Terminal() ||
		!got[0].StartTime.Equal(since.Add(time.Hour)) || got[0].EndTime == nil ||
		!got[0].EndTime.Equal(since.Add(65*time.Minute)) {
		t.Fatalf("first = %+v", got)
	}
	if got[1].Status != "running" || got[1].Terminal() || got[1].EndTime != nil || got[1].EventID != "" {
		t.Fatalf("second = %+v", got[1])
	}
}

func TestListInvocationsQuery(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"invocations":[]}`))
	}))
	defer srv.Close()
	h := NewHub(hubpkg.NewClient(srv.URL))
	got, err := h.ListInvocations(context.Background(), "c", "agent-1", time.Date(2026, 11, 21, 2, 0, 0, 0, time.UTC))
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if query != "agent=agent-1&limit=20&since=2026-11-21T02%3A00%3A00Z" {
		t.Fatalf("query = %q", query)
	}
}

func TestGetAgentLLMReadsProviderModelAndURL(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{"id":"agent-1","llm":{"provider":"custom","model":"m9"},"customProvider":{"url":"https://llm.example"}}`)
	got, err := h.GetAgentLLM(context.Background(), "c", "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	if r := (*seen)[0]; r.method != "GET" || r.path != "/api/v1/agents/agent-1" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	if got != (AgentLLM{Provider: "custom", Model: "m9", CustomURL: "https://llm.example"}) {
		t.Fatalf("got = %+v", got)
	}

	h, _ = dreamerHub(t, 200, `{"llm":{"provider":"anthropic","model":"m1"}}`)
	if got, err := h.GetAgentLLM(context.Background(), "c", "agent-1"); err != nil || got != (AgentLLM{Provider: "anthropic", Model: "m1"}) {
		t.Fatalf("got = %+v err %v", got, err)
	}
	h, _ = dreamerHub(t, 403, `{}`)
	if _, err := h.GetAgentLLM(context.Background(), "c", "agent-1"); RefusalStatus(err) != 403 {
		t.Fatalf("err = %v, want the 403", err)
	}
}

func TestListAgentsDecodesEnabledTools(t *testing.T) {
	h, _ := dreamerHub(t, 200, `{"items":[{"id":"a","name":"A","enabledTools":["Read","mcp__plugin-memory"]}],"total":1}`)
	got, _, err := h.ListAgentsComplete(context.Background(), "c")
	if err != nil || len(got) != 1 {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if want := []string{"Read", ToolGrant}; fmt.Sprint(got[0].EnabledTools) != fmt.Sprint(want) {
		t.Fatalf("enabledTools = %v, want %v", got[0].EnabledTools, want)
	}
}

// TestSetAgentToolsSendsOnlyTheGrant: the write is a PUT on the agent carrying
// enabledTools and nothing else, so the hub keeps every other field; an empty list is
// sent as [] (a grant of nothing), never null (which the hub reads as "keep").
func TestSetAgentToolsSendsOnlyTheGrant(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{}`)
	if err := h.SetAgentTools(context.Background(), "c", "a-1", []string{"Read", ToolGrant}); err != nil {
		t.Fatal(err)
	}
	r := (*seen)[0]
	if r.method != "PUT" || r.path != "/api/v1/agents/a-1" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	if r.raw != `{"enabledTools":["Read","mcp__plugin-memory"]}` {
		t.Fatalf("body = %s", r.raw)
	}

	h, seen = dreamerHub(t, 200, `{}`)
	if err := h.SetAgentTools(context.Background(), "c", "a-1", nil); err != nil {
		t.Fatal(err)
	}
	if r := (*seen)[0]; r.raw != `{"enabledTools":[]}` {
		t.Fatalf("body = %s, want an empty list", r.raw)
	}

	h, _ = dreamerHub(t, 400, `{"error":"enabledTools not in image"}`)
	if err := h.SetAgentTools(context.Background(), "c", "a-1", []string{ToolGrant}); err == nil {
		t.Fatal("a 400 must surface")
	}
}

func TestGetAgentTools(t *testing.T) {
	h, seen := dreamerHub(t, 200, `{"id":"a-1","enabledTools":["Read","mcp__plugin-memory"]}`)
	got, err := h.GetAgentTools(context.Background(), "c", "a-1")
	if err != nil || fmt.Sprint(got) != fmt.Sprint([]string{"Read", ToolGrant}) {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if r := (*seen)[0]; r.method != "GET" || r.path != "/api/v1/agents/a-1" {
		t.Fatalf("request = %s %s", r.method, r.path)
	}
	h, _ = dreamerHub(t, 404, ``)
	if _, err := h.GetAgentTools(context.Background(), "c", "a-1"); !IsNotFound(err) {
		t.Fatalf("404 must read as not found: %v", err)
	}
}
