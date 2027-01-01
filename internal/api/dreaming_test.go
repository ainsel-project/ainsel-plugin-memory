package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

const testKey = "sk-very-secret-provider-key"

type dreamEnv struct {
	h     http.Handler
	hub   *setup.FakeHub
	d     *dreamqueue.Driver
	set   *settings.Store
	binds *dream.Store
	kick  chan struct{}
	act   *activity.Store
}

func newDreamEnv(t *testing.T, withBox bool) *dreamEnv {
	t.Helper()
	dir := t.TempDir()
	store, err := setup.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	binds, err := dream.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	set, err := settings.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	q, err := dreamqueue.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	act, err := activity.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(); _ = binds.Close(); _ = set.Close(); _ = q.Close(); _ = act.Close() })
	var box *secret.Box
	if withBox {
		box, err = secret.FromEnv(base64.StdEncoding.EncodeToString(make([]byte, 32)))
		if err != nil {
			t.Fatal(err)
		}
	}
	hb := setupHub()
	hb.Triggers = map[string]bool{}
	hb.InvocationsByAgent = map[string][]setup.Invocation{}
	d := &dreamqueue.Driver{Hub: hb, Binds: binds, Settings: set, Q: q}
	kick := make(chan struct{}, 1)
	h := NewSetup(hb, store, binds, set, &Dreaming{Box: box, Driver: d, Queue: q, Activity: act}, kick)
	return &dreamEnv{h: h, hub: hb, d: d, set: set, binds: binds, kick: kick, act: act}
}

func (e *dreamEnv) bind(t *testing.T, target string) {
	t.Helper()
	if err := e.binds.Bind(context.Background(), dream.Binding{Dreamer: "d-" + target, Target: target, GroupID: "g-1", TriggerID: "t-" + target}); err != nil {
		t.Fatal(err)
	}
	e.hub.Triggers["t-"+target] = true
}

func (e *dreamEnv) put(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return setupPut(t, e.h, "/api/setup/settings", body, adminContext)
}

const validOn = `{"dreamingOn":true,"provider":"anthropic","model":"claude-x","apiKey":"` + testKey + `"}`

func TestSettingsNeverReturnTheKey(t *testing.T) {
	e := newDreamEnv(t, true)
	rec := e.put(t, validOn)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", rec.Code, rec.Body)
	}
	for _, body := range []string{rec.Body.String(), setupGet(t, e.h, "/api/setup/settings", callerToken, adminContext).Body.String()} {
		if strings.Contains(body, testKey) || strings.Contains(strings.ToLower(body), "cipher") || strings.Contains(strings.ToLower(body), "nonce") {
			t.Errorf("body leaks the key or its ciphertext: %s", body)
		}
		var v settingsView
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatal(err)
		}
		if !v.KeySet || !v.DreamingOn || !v.DreamingKeyConfigured || v.KeyUnreadable || v.Provider != "anthropic" || v.Frequency != "daily" || v.StartTime != "02:00" {
			t.Errorf("view = %+v", v)
		}
	}
	s, _ := e.set.Get(context.Background())
	if s.KeyCipher == "" || s.KeyCipher == testKey || s.KeyVersion != 1 {
		t.Errorf("stored cipher %q version %d", s.KeyCipher, s.KeyVersion)
	}
	if len(e.kick) != 1 {
		t.Error("a dreaming change did not kick the loop")
	}
}

func TestKeyVersionBumpsOnlyWhenAKeyIsSent(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	e.put(t, `{"model":"claude-y"}`)
	if s, _ := e.set.Get(context.Background()); s.KeyVersion != 1 || s.Model != "claude-y" || !s.KeySet() {
		t.Fatalf("after a model change: %+v", s)
	}
	e.put(t, `{"apiKey":"another"}`)
	if s, _ := e.set.Get(context.Background()); s.KeyVersion != 2 {
		t.Fatalf("key version = %d, want 2", s.KeyVersion)
	}
}

func TestKeyUnreadableWhenTheBoxCannotOpenIt(t *testing.T) {
	e := newDreamEnv(t, true)
	if _, err := e.set.Update(context.Background(), "x", func(s *settings.Settings) { s.KeyCipher, s.KeyNonce = "AAAA", "AAAA" }); err != nil {
		t.Fatal(err)
	}
	v := decodeSettings(t, setupGet(t, e.h, "/api/setup/settings", callerToken, adminContext))
	if !v.KeySet || !v.KeyUnreadable {
		t.Errorf("view = %+v, want keySet and keyUnreadable", v)
	}
}

func TestEmptyAPIKeyIsRefused(t *testing.T) {
	e := newDreamEnv(t, true)
	for _, k := range []string{`""`, `"  "`} {
		if rec := e.put(t, `{"apiKey":`+k+`}`); rec.Code != http.StatusBadRequest {
			t.Errorf("apiKey %s = %d, want 400", k, rec.Code)
		}
	}
	if s, _ := e.set.Get(context.Background()); s.KeySet() {
		t.Error("an empty key was stored")
	}
}

func TestTurningOnWithoutModelIsRefusedNamingIt(t *testing.T) {
	e := newDreamEnv(t, true)
	rec := e.put(t, `{"dreamingOn":true,"provider":"anthropic","apiKey":"k"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model") {
		t.Fatalf("= %d %s, want 400 naming model", rec.Code, rec.Body)
	}
	if s, _ := e.set.Get(context.Background()); s.DreamingOn || s.KeySet() {
		t.Errorf("a refused change was stored: %+v", s)
	}
}

func TestTurningOnWithoutAKeyIsRefusedNamingIt(t *testing.T) {
	e := newDreamEnv(t, true)
	rec := e.put(t, `{"dreamingOn":true,"provider":"anthropic","model":"m"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "apiKey") {
		t.Fatalf("= %d %s, want 400 naming apiKey", rec.Code, rec.Body)
	}
}

func TestTurningOnWithoutDreamingKeyIs409(t *testing.T) {
	e := newDreamEnv(t, false)
	rec := e.put(t, validOn)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "dreaming key not configured") {
		t.Fatalf("= %d %s, want 409", rec.Code, rec.Body)
	}
	if rec.Code == http.StatusConflict && strings.Contains(rec.Body.String(), testKey) {
		t.Error("the key is echoed")
	}
	if rec := e.put(t, `{"apiKey":"k"}`); rec.Code != http.StatusConflict {
		t.Errorf("sending a key without a box = %d, want 409", rec.Code)
	}
	// Memory settings stay usable without the box, and the view says why.
	rec = e.put(t, `{"memoryAll":true}`)
	if v := decodeSettings(t, rec); !v.MemoryAll || v.DreamingKeyConfigured {
		t.Errorf("view = %+v", v)
	}
}

func TestProviderCannotBeClearedWhileDreamersExist(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	e.bind(t, "a-1")
	rec := e.put(t, `{"provider":"  "}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "provider cannot be cleared while dreamers exist") {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if s, _ := e.set.Get(context.Background()); s.Provider != "anthropic" {
		t.Errorf("provider = %q", s.Provider)
	}
}

func TestBadFrequencyIsRefusedWhileOn(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	if rec := e.put(t, `{"frequency":"hourly"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "frequency") {
		t.Errorf("= %d %s", rec.Code, rec.Body)
	}
}

func TestRunNowWhileOffIs409(t *testing.T) {
	e := newDreamEnv(t, true)
	rec := setupPost(t, e.h, "/api/setup/dreaming/run", `{}`, callerToken, adminContext)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "dreaming is off") {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
}

func TestRunNowQueuesAndUnknownAgentIs404(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	e.bind(t, "a-1")
	e.bind(t, "a-2")
	if rec := setupPost(t, e.h, "/api/setup/dreaming/run", `{"agentId":"a-nope"}`, callerToken, adminContext); rec.Code != http.StatusNotFound {
		t.Errorf("unknown agent = %d, want 404", rec.Code)
	}
	if rec := setupPost(t, e.h, "/api/setup/dreaming/run", ``, callerToken, adminContext); rec.Code != http.StatusAccepted {
		t.Fatalf("run all = %d: %s", rec.Code, rec.Body)
	}
	if rec := setupPost(t, e.h, "/api/setup/dreaming/run", `{"agentId":"a-2"}`, callerToken, adminContext); rec.Code != http.StatusAccepted {
		t.Fatalf("run one = %d: %s", rec.Code, rec.Body)
	}
}

type statusBody struct {
	Agents []struct {
		AgentID  string `json:"agentId"`
		Name     string `json:"name"`
		State    string `json:"state"`
		Position int    `json:"position"`
	} `json:"agents"`
	NextRoundAt  *string `json:"nextRoundAt"`
	CurrentRound *struct {
		Done  int `json:"done"`
		Total int `json:"total"`
	} `json:"currentRound"`
}

func TestStatusListsQueuePositions(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	e.bind(t, "a-1")
	e.bind(t, "a-2")
	setupPost(t, e.h, "/api/setup/dreaming/run", `{}`, callerToken, adminContext)
	setupPost(t, e.h, "/api/setup/dreaming/run", `{"agentId":"a-2"}`, callerToken, adminContext)
	rec := setupGet(t, e.h, "/api/setup/dreaming/status", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("= %d: %s", rec.Code, rec.Body)
	}
	var st statusBody
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 2 {
		t.Fatalf("agents = %+v", st.Agents)
	}
	by := map[string]int{}
	for _, a := range st.Agents {
		if a.State != "queued" {
			t.Errorf("%s state = %q, want queued", a.AgentID, a.State)
		}
		by[a.AgentID] = a.Position
	}
	if by["a-2"] != 1 || by["a-1"] != 2 {
		t.Errorf("positions = %v, want a-2 first after run-now-one", by)
	}
	for _, a := range st.Agents {
		if a.AgentID == "a-1" && a.Name != "Alpha" {
			t.Errorf("name = %q, want Alpha", a.Name)
		}
	}
	if st.NextRoundAt == nil || st.CurrentRound == nil || st.CurrentRound.Total != 2 || st.CurrentRound.Done != 0 {
		t.Errorf("status = %+v", st)
	}
}

func TestDreamingRoutesAreAdminOnly(t *testing.T) {
	e := newDreamEnv(t, true)
	for _, caller := range []string{plainContext, contextFor(hub.Caller{Kind: "agent", IsAdmin: true})} {
		if rec := setupPost(t, e.h, "/api/setup/dreaming/run", `{}`, callerToken, caller); rec.Code != http.StatusForbidden {
			t.Errorf("run = %d, want 403", rec.Code)
		}
		if rec := setupGet(t, e.h, "/api/setup/dreaming/status", callerToken, caller); rec.Code != http.StatusForbidden {
			t.Errorf("status = %d, want 403", rec.Code)
		}
	}
	if rec := setupGet(t, e.h, "/api/setup/dreaming/status", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credential = %d, want 401", rec.Code)
	}
}

func TestScheduleOrKeyOnlyChangesKickTheLoop(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	for _, body := range []string{`{"frequency":"weekly"}`, `{"startTime":"03:30"}`, `{"startWeekday":3}`, `{"apiKey":"rotated"}`} {
		<-e.kick
		if len(e.kick) != 0 {
			t.Fatal("kick channel not drained")
		}
		if rec := e.put(t, body); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", body, rec.Code, rec.Body)
		}
		if len(e.kick) != 1 {
			t.Errorf("%s did not kick the loop", body)
		}
	}
}

func TestScheduleFieldsAreValidatedEvenWithDreamingOff(t *testing.T) {
	e := newDreamEnv(t, true)
	for body, field := range map[string]string{
		`{"frequency":"hourly"}`:  "frequency",
		`{"startTime":"25:00"}`:   "startTime",
		`{"startWeekday":9}`:      "startWeekday",
		`{"maxOutputTokens":512}`: "maxOutputTokens",
	} {
		rec := e.put(t, body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), field) {
			t.Errorf("%s = %d %s, want 400 naming %s", body, rec.Code, rec.Body, field)
		}
	}
	if s, _ := e.set.Get(context.Background()); s.Frequency != "" || s.StartTime != "" || s.StartWeekday != 0 || s.MaxOutputTokens != 0 {
		t.Errorf("a refused setting was stored: %+v", s)
	}
	if rec := e.put(t, `{"maxOutputTokens":32768}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"maxOutputTokens":32768`) {
		t.Errorf("limit = %d %s, want it stored and returned", rec.Code, rec.Body)
	}
	if s, _ := e.set.Get(context.Background()); s.MaxOutputTokens != 32768 {
		t.Errorf("stored limit = %d, want 32768", s.MaxOutputTokens)
	}
}

func TestDreamingRoutesAreGatedWithoutSettings(t *testing.T) {
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	h := NewSetup(setupHub(), store, nil, nil, nil, nil)
	if rec := setupGet(t, h, "/api/setup/dreaming/status", callerToken, plainContext); rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	if rec := setupPost(t, h, "/api/setup/dreaming/run", `{}`, callerToken, plainContext); rec.Code != http.StatusForbidden {
		t.Errorf("run = %d, want 403", rec.Code)
	}
	if rec := setupGet(t, h, "/api/setup/dreaming/status", callerToken, adminContext); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("admin status = %d, want 503", rec.Code)
	}
}

func TestDaysParamIsClamped(t *testing.T) {
	e := newDreamEnv(t, true)
	e.bind(t, "a-1")
	if err := e.act.RecordChanges(context.Background(), []activity.Change{
		{Dreamer: "d-a-1", Target: "a-1", Tool: "delete_memories", MemoryID: "m", Before: "b"},
	}); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{"": 30, "?days=7": 7, "?days=0": 1, "?days=-4": 1, "?days=500": 90, "?days=x": 30} {
		rec := setupGet(t, e.h, "/api/setup/dreaming/metrics"+q, callerToken, adminContext)
		if rec.Code != http.StatusOK {
			t.Fatalf("%q = %d: %s", q, rec.Code, rec.Body)
		}
		var m struct {
			Days   int        `json:"days"`
			Nights []struct{} `json:"nights"`
			Totals struct {
				Forgotten int `json:"forgotten"`
			} `json:"totals"`
			Agents []struct {
				AgentID string `json:"agentId"`
			} `json:"agents"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m.Days != want || len(m.Nights) != want || m.Totals.Forgotten != 1 || len(m.Agents) != 1 {
			t.Errorf("%q: days=%d nights=%d forgotten=%d agents=%d, want days %d", q, m.Days, len(m.Nights), m.Totals.Forgotten, len(m.Agents), want)
		}
	}
}

func TestMetricsRouteIsAdminOnly(t *testing.T) {
	e := newDreamEnv(t, true)
	if rec := setupGet(t, e.h, "/api/setup/dreaming/metrics", callerToken, plainContext); rec.Code != http.StatusForbidden {
		t.Errorf("non-admin = %d, want 403", rec.Code)
	}
	if rec := setupGet(t, e.h, "/api/setup/dreaming/metrics", "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no credential = %d, want 401", rec.Code)
	}
}

func TestStatusLastRunCarriesTheEventAndTheDuration(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	e.bind(t, "a-1")
	ctx := context.Background()
	if err := e.d.RunNowAll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC()
	end := start.Add(42 * time.Second)
	e.hub.InvocationsByAgent["d-a-1"] = []setup.Invocation{{ID: "inv-1", EventID: "evt-1", Status: "success", StartTime: start, EndTime: &end}}
	if err := e.d.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Agents []struct {
			LastRun *struct {
				InvocationID    string `json:"invocationId"`
				EventID         string `json:"eventId"`
				DurationSeconds *int64 `json:"durationSeconds"`
			} `json:"lastRun"`
		} `json:"agents"`
	}
	rec := setupGet(t, e.h, "/api/setup/dreaming/status", callerToken, adminContext)
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Agents) != 1 || st.Agents[0].LastRun == nil {
		t.Fatalf("status = %s", rec.Body)
	}
	if lr := st.Agents[0].LastRun; lr.EventID != "evt-1" || lr.InvocationID != "inv-1" || lr.DurationSeconds == nil || *lr.DurationSeconds != 42 {
		t.Fatalf("lastRun = %s", rec.Body)
	}
	var m struct {
		Agents []struct {
			LastRun *struct {
				EventID         string `json:"eventId"`
				DurationSeconds *int64 `json:"durationSeconds"`
			} `json:"lastRun"`
		} `json:"agents"`
	}
	rec = setupGet(t, e.h, "/api/setup/dreaming/metrics", callerToken, adminContext)
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Agents) != 1 || m.Agents[0].LastRun == nil || m.Agents[0].LastRun.EventID != "evt-1" ||
		m.Agents[0].LastRun.DurationSeconds == nil || *m.Agents[0].LastRun.DurationSeconds != 42 {
		t.Fatalf("metrics = %s", rec.Body)
	}
}

func TestProviderCannotBeSetWhileDreamersAreBeingAdopted(t *testing.T) {
	e := newDreamEnv(t, true)
	e.bind(t, "a-1") // a #33 binding; the settings name no provider yet
	for _, body := range []string{`{"provider":"anthropic"}`, validOn} {
		rec := e.put(t, body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "dreaming settings are being adopted from existing dreamers; try again shortly") {
			t.Fatalf("%s = %d %s, want 409", body, rec.Code, rec.Body)
		}
	}
	if s, _ := e.set.Get(context.Background()); s.Provider != "" || s.KeySet() {
		t.Errorf("settings changed: %+v", s)
	}
	// Fields other than the provider are still accepted.
	if rec := e.put(t, `{"memoryAll":true}`); rec.Code != http.StatusOK {
		t.Errorf("memoryAll = %d %s", rec.Code, rec.Body)
	}
}

func TestChangingProviderNeedsANewKey(t *testing.T) {
	e := newDreamEnv(t, true)
	e.put(t, validOn)
	rec := e.put(t, `{"provider":"openai","model":"gpt-x"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "apiKey is required when the provider changes") {
		t.Fatalf("= %d %s, want 400", rec.Code, rec.Body)
	}
	if s, _ := e.set.Get(context.Background()); s.Provider != "anthropic" {
		t.Errorf("provider = %q", s.Provider)
	}
	if rec := e.put(t, `{"provider":"anthropic","model":"claude-y"}`); rec.Code != http.StatusOK {
		t.Errorf("same provider = %d %s", rec.Code, rec.Body)
	}
	if rec := e.put(t, `{"provider":"openai","model":"gpt-x","apiKey":"sk-openai"}`); rec.Code != http.StatusOK {
		t.Errorf("with a key = %d %s", rec.Code, rec.Body)
	}
}
