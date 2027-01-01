package setup_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"log"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/content"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

const convergeKey = "sk-converge-secret"

// testBox is a Box on a fixed 32-byte key.
func testBox(t *testing.T) *secret.Box {
	t.Helper()
	b, err := secret.FromEnv(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// dreamingOn is the settings with dreaming on, anthropic/m1 and a sealed key at version 1.
func dreamingOn(t *testing.T, box *secret.Box) settings.Settings {
	t.Helper()
	c, n, err := box.Seal(convergeKey)
	if err != nil {
		t.Fatal(err)
	}
	return settings.Settings{DreamingOn: true, Provider: "anthropic", Model: "m1", KeyCipher: c, KeyNonce: n, KeyVersion: 1}
}

// convergeHub is two wired-able agents in one plugin group on one plain image.
func convergeHub() *setup.FakeHub {
	return &setup.FakeHub{
		Agents: []setup.AgentState{
			{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"},
			{ID: "a-2", Name: "Beta", ImageID: "img-1", GroupID: "g-1"},
		},
		Images: map[string]setup.ImageState{"img-1": {ID: "img-1", MCPServers: []string{setup.MCPServerName}}},
		Groups: []string{"g-1"},
		Cred:   "bg-cred",
	}
}

// converge runs one Converge pass as the loop would: the hub's own listing, images and groups.
func converge(t *testing.T, hub *setup.FakeHub, binds *dream.Store, store *setup.Store, box *secret.Box, s settings.Settings) []setup.DreamOutcome {
	t.Helper()
	agents, err := hub.ListAgents(context.Background(), "bg-cred")
	if err != nil {
		t.Fatal(err)
	}
	return setup.Converge(context.Background(), hub, binds, store, box, s, agents, hub.Images, hub.Groups)
}

func statusOf(out []setup.DreamOutcome, agentID string) string {
	for _, o := range out {
		if o.AgentID == agentID {
			return o.Status
		}
	}
	return ""
}

func bindingFor(t *testing.T, binds *dream.Store, target string) (dream.Binding, bool) {
	t.Helper()
	all, err := binds.All(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range all {
		if b.Target == target {
			return b, true
		}
	}
	return dream.Binding{}, false
}

func TestConvergeCreatesADisabledTriggerPerEligibleTarget(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "created" || statusOf(out, "a-2") != "created" {
		t.Fatalf("outcomes = %+v, want both created", out)
	}
	if len(hub.CreatedTriggers) != 2 {
		t.Fatalf("triggers = %+v, want two", hub.CreatedTriggers)
	}
	for _, tr := range hub.CreatedTriggers {
		if tr.Enabled || tr.Schedule != setup.PlaceholderSchedule || tr.Prompt != setup.DreamPrompt {
			t.Errorf("trigger = %+v, want disabled on the placeholder schedule", tr)
		}
	}
	want := setup.DreamerAgent{
		Name: "dreamer-a-1", DisplayName: "Dreamer for Alpha", GroupID: "g-1", ImageID: "img-1",
		PersonaText: content.DreamerPersona(), Provider: "anthropic", Model: "m1",
		Skills: []string{setup.DreamSkillName},
	}
	if got := hub.CreatedAgents[0]; got.String() != want.String() || got.PersonaText != want.PersonaText {
		t.Errorf("dreamer = %v, want %v", got, want)
	}
	if len(hub.CreatedAgents[0].EnabledTools) != 0 {
		t.Errorf("enabledTools = %v, want none", hub.CreatedAgents[0].EnabledTools)
	}
	b, ok := bindingFor(t, binds, "a-1")
	if !ok || b.Dreamer != "agent-1" || b.TriggerID != "cron-1" || b.KeyVersion != 1 || b.LLM != setup.LLMFingerprint(s) {
		t.Fatalf("binding = %+v, want dreamer, trigger, key version and fingerprint", b)
	}
	// The target is wired already: no image is written.
	for _, w := range hub.Writes {
		if strings.HasPrefix(w, "update img") || strings.HasPrefix(w, "tools ") {
			t.Errorf("image write %q, want none", w)
		}
	}

	// A second pass changes nothing.
	n := len(hub.Writes)
	if out := converge(t, hub, binds, store, box, s); len(out) != 0 || len(hub.Writes) != n {
		t.Fatalf("second pass outcomes %+v writes %v", out, hub.Writes[n:])
	}
}

func TestConvergeBlocksCreationWithoutAKey(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)
	s.KeyCipher, s.KeyNonce = "", ""

	out := converge(t, hub, binds, store, box, s)
	if len(out) != 2 {
		t.Fatalf("outcomes = %+v", out)
	}
	for _, o := range out {
		if o.Status != "blocked" || o.Message != "enter the key to cover new agents" {
			t.Errorf("outcome = %+v, want blocked asking for the key", o)
		}
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}

	// No Box is the same as no key.
	out = converge(t, hub, binds, store, nil, dreamingOn(t, box))
	if statusOf(out, "a-1") != "blocked" || len(hub.Writes) != 0 {
		t.Errorf("nil box: outcomes %+v writes %v", out, hub.Writes)
	}
}

// boundHub is convergeHub with a dreamer per target already made and bound at the
// given key version and fingerprint.
func boundHub(t *testing.T, binds *dream.Store, keyVersion int, llm string) *setup.FakeHub {
	t.Helper()
	hub := convergeHub()
	hub.Triggers = map[string]bool{}
	hub.AgentLLMs = map[string]setup.AgentLLM{}
	for _, id := range []string{"a-1", "a-2"} {
		d := "d-" + id
		hub.Agents = append(hub.Agents, setup.AgentState{ID: d, Name: "Dreamer", ImageID: "img-1", GroupID: "g-1",
			Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy})
		hub.Triggers["cron-"+id] = true
		hub.AgentLLMs[d] = setup.AgentLLM{Provider: "anthropic", Model: "m1"}
		if err := binds.Bind(context.Background(), dream.Binding{
			Dreamer: d, Target: id, GroupID: "g-1", ImageID: "img-1", TriggerID: "cron-" + id,
			KeyVersion: keyVersion, LLM: llm,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return hub
}

func TestKeyChangeUpdatesEachDreamerOnce(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, setup.LLMFingerprint(s))
	store := wiredFor(t, hub)
	s.KeyVersion = 2
	hub.UpdateLLMFailNext = 1

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "failed" || statusOf(out, "a-2") != "updated" {
		t.Fatalf("first pass = %+v, want a-1 failed and a-2 updated", out)
	}
	b1, _ := bindingFor(t, binds, "a-1")
	b2, _ := bindingFor(t, binds, "a-2")
	if b1.KeyVersion != 1 || b2.KeyVersion != 2 {
		t.Fatalf("versions = %d, %d; want 1, 2", b1.KeyVersion, b2.KeyVersion)
	}

	out = converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "updated" || statusOf(out, "a-2") != "" {
		t.Fatalf("second pass = %+v, want only a-1 updated", out)
	}
	b1, _ = bindingFor(t, binds, "a-1")
	if b1.KeyVersion != 2 {
		t.Fatalf("a-1 version = %d, want 2", b1.KeyVersion)
	}
	if hub.LLMUpdateAttempts != 3 {
		t.Fatalf("UpdateDreamerLLM calls = %d, want 3", hub.LLMUpdateAttempts)
	}
	for _, u := range hub.LLMUpdates {
		if u.Req.Provider != "anthropic" || u.Req.Model != "m1" || !u.KeySent {
			t.Errorf("update = %+v, want the settings' model with the key", u)
		}
	}
	if len(hub.CreatedAgents) != 0 || len(hub.DeletedAgents) != 0 {
		t.Errorf("created %v deleted %v, want updates in place", hub.CreatedAgents, hub.DeletedAgents)
	}
}

func TestModelChangeUpdatesDreamers(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, setup.LLMFingerprint(s))
	store := wiredFor(t, hub)
	s.Model = "m2"

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "updated" || statusOf(out, "a-2") != "updated" {
		t.Fatalf("outcomes = %+v", out)
	}
	if len(hub.LLMUpdates) != 2 || hub.LLMUpdates[0].Req.Model != "m2" {
		t.Fatalf("updates = %+v", hub.LLMUpdates)
	}
	for _, id := range []string{"a-1", "a-2"} {
		if b, _ := bindingFor(t, binds, id); b.LLM != "anthropic|m2|" {
			t.Errorf("%s llm = %q", id, b.LLM)
		}
	}
	if out := converge(t, hub, binds, store, box, s); len(out) != 0 {
		t.Errorf("second pass = %+v, want nothing", out)
	}

	// Without a key, a stale dreamer is left as it is.
	s.Model, s.KeyCipher, s.KeyNonce = "m3", "", ""
	n := hub.LLMUpdateAttempts
	if out := converge(t, hub, binds, store, box, s); len(out) != 0 || hub.LLMUpdateAttempts != n {
		t.Errorf("keyless pass = %+v, attempts %d", out, hub.LLMUpdateAttempts-n)
	}
}

func TestExcludedTargetIsTornDown(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, setup.LLMFingerprint(s))
	store := wiredFor(t, hub)
	s.Excluded = []string{"a-1"}

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "removed" || statusOf(out, "a-2") != "" {
		t.Fatalf("outcomes = %+v", out)
	}
	if !slices.Equal(hub.DeletedTriggers, []string{"cron-a-1"}) || !slices.Equal(hub.DeletedAgents, []string{"d-a-1"}) {
		t.Fatalf("deleted triggers %v agents %v", hub.DeletedTriggers, hub.DeletedAgents)
	}
	if _, ok := bindingFor(t, binds, "a-1"); ok {
		t.Fatal("a-1 still bound")
	}
	if _, ok := bindingFor(t, binds, "a-2"); !ok {
		t.Fatal("a-2 lost its dreamer")
	}

	// An unwired target is torn down the same way.
	if err := store.Delete(context.Background(), "a-2"); err != nil {
		t.Fatal(err)
	}
	if out := converge(t, hub, binds, store, box, s); statusOf(out, "a-2") != "removed" {
		t.Fatalf("unwired: %+v", out)
	}
}

func TestDreamingOffTearsEverythingDown(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, setup.LLMFingerprint(s))
	store := wiredFor(t, hub)
	s.DreamingOn = false

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "removed" || statusOf(out, "a-2") != "removed" {
		t.Fatalf("outcomes = %+v", out)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("bindings = %+v", all)
	}
	if len(hub.DeletedAgents) != 2 || len(hub.DeletedTriggers) != 2 || len(hub.CreatedAgents) != 0 {
		t.Fatalf("deleted agents %v triggers %v created %v", hub.DeletedAgents, hub.DeletedTriggers, hub.CreatedAgents)
	}
	// With no key and no Box, teardown still happens.
	binds2 := dreamStore(t)
	hub2 := boundHub(t, binds2, 1, "x")
	if out := converge(t, hub2, binds2, wiredFor(t, hub2), nil, settings.Settings{}); len(out) != 2 {
		t.Fatalf("keyless off = %+v", out)
	}
}

func TestConvergeNeverTargetsADreamer(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, setup.LLMFingerprint(s))
	// A plugin-made dreamer the bindings do not know, and the bound dreamers, all wired.
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "d-stray", Name: "Stray", ImageID: "img-1", GroupID: "g-1",
		Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy})
	store := wiredFor(t, hub)

	out := converge(t, hub, binds, store, box, s)
	if len(hub.CreatedAgents) != 0 {
		t.Fatalf("created %v, want no dreamer for a dreamer", hub.CreatedAgents)
	}
	// The unbound plugin dreamer is a stray, and is deleted; the bound ones stay.
	if len(out) != 1 || out[0].AgentID != "d-stray" || out[0].Status != "removed" || !slices.Equal(hub.DeletedAgents, []string{"d-stray"}) {
		t.Fatalf("outcomes %+v deleted %v, want only the stray removed", out, hub.DeletedAgents)
	}
}

// liveDreamersFor counts the plugin dreamers on the hub made for target.
func liveDreamersFor(hub *setup.FakeHub, target string) int {
	n := 0
	for _, a := range hub.Agents {
		if setup.IsDreamer(a, nil) && a.Name == "Dreamer for "+target {
			n++
		}
	}
	return n
}

// lostCreateHub makes the dreamer but answers the create with an error, once: the
// response lost on the way back.
type lostCreateHub struct {
	*setup.FakeHub
	lose bool
}

func (l *lostCreateHub) CreateAgent(ctx context.Context, cred string, r setup.DreamerAgent) (string, error) {
	id, err := l.FakeHub.CreateAgent(ctx, cred, r)
	if err == nil && l.lose {
		l.lose = false
		return "", setup.ServerErr()
	}
	return id, err
}

func convergeWith(t *testing.T, h setup.Hub, fake *setup.FakeHub, binds *dream.Store, store *setup.Store, box *secret.Box, s settings.Settings) []setup.DreamOutcome {
	t.Helper()
	agents, err := fake.ListAgents(context.Background(), "bg-cred")
	if err != nil {
		t.Fatal(err)
	}
	return setup.Converge(context.Background(), h, binds, store, box, s, agents, fake.Images, fake.Groups)
}

func TestALostCreateLeavesNoSecondDreamer(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = hub.Agents[:1]
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)
	lost := &lostCreateHub{FakeHub: hub, lose: true}

	out := convergeWith(t, lost, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "failed" || liveDreamersFor(hub, "Alpha") != 1 {
		t.Fatalf("pass 1: %+v, live %d", out, liveDreamersFor(hub, "Alpha"))
	}
	out = convergeWith(t, lost, hub, binds, store, box, s)
	if statusOf(out, "agent-1") != "removed" || statusOf(out, "a-1") != "blocked" || len(hub.CreatedAgents) != 1 {
		t.Fatalf("pass 2: %+v created %v, want the stray removed and nothing created", out, hub.CreatedAgents)
	}
	if liveDreamersFor(hub, "Alpha") != 0 {
		t.Fatalf("pass 2 left %d dreamers", liveDreamersFor(hub, "Alpha"))
	}
	out = convergeWith(t, lost, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "created" || len(hub.CreatedAgents) != 2 || liveDreamersFor(hub, "Alpha") != 1 {
		t.Fatalf("pass 3: %+v, live %d", out, liveDreamersFor(hub, "Alpha"))
	}
	if out := convergeWith(t, lost, hub, binds, store, box, s); len(out) != 0 || liveDreamersFor(hub, "Alpha") != 1 {
		t.Fatalf("pass 4: %+v", out)
	}
}

func TestAFailedRollbackIsCleanedUpLater(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = hub.Agents[:1]
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)
	hub.CreateTriggerErr = setup.ServerErr()
	hub.DeletedAgentsFail = true // the rollback delete fails too

	if out := converge(t, hub, binds, store, box, s); statusOf(out, "a-1") != "failed" || liveDreamersFor(hub, "Alpha") != 1 {
		t.Fatalf("pass 1: %+v", out)
	}
	hub.CreateTriggerErr = nil
	// Still failing to delete: the stray stays, and nothing new is made beside it.
	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "agent-1") != "failed" || statusOf(out, "a-1") != "blocked" || len(hub.CreatedAgents) != 1 {
		t.Fatalf("pass 2: %+v created %v", out, hub.CreatedAgents)
	}
	hub.DeletedAgentsFail = false
	if out := converge(t, hub, binds, store, box, s); statusOf(out, "agent-1") != "removed" || liveDreamersFor(hub, "Alpha") != 0 {
		t.Fatalf("pass 3: %+v", out)
	}
	if out := converge(t, hub, binds, store, box, s); statusOf(out, "a-1") != "created" || liveDreamersFor(hub, "Alpha") != 1 {
		t.Fatalf("pass 4: %+v", out)
	}
	if all, _ := binds.All(context.Background()); len(all) != 1 {
		t.Fatalf("bindings = %+v", all)
	}
}

func TestAStrayInARevokedGroupIsLeftAlone(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = append(hub.Agents[:1], setup.AgentState{ID: "d-other", Name: "Dreamer for Someone", ImageID: "img-1", GroupID: "g-2",
		Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy})
	store := wiredFor(t, hub)

	out := converge(t, hub, binds, store, box, dreamingOn(t, box))
	if len(hub.DeletedAgents) != 0 || statusOf(out, "d-other") != "" {
		t.Fatalf("outcomes %+v deleted %v, want the stray in g-2 untouched", out, hub.DeletedAgents)
	}
	if statusOf(out, "a-1") != "created" {
		t.Fatalf("outcomes %+v, want a-1 created in g-1", out)
	}
}

func TestOldEnabledTriggerIsDisabled(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	// #33's bindings: no key version, no fingerprint, an enabled nightly trigger.
	hub := boundHub(t, binds, 0, "")
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)
	s.KeyCipher, s.KeyNonce, s.KeyVersion = "", "", 0 // adopted: no key yet

	converge(t, hub, binds, store, box, s)
	if len(hub.TriggerUpdates) != 2 {
		t.Fatalf("trigger updates = %+v, want both old triggers disabled", hub.TriggerUpdates)
	}
	for _, u := range hub.TriggerUpdates {
		if u.Update.Enabled == nil || *u.Update.Enabled {
			t.Errorf("update = %+v, want enabled: false", u)
		}
	}
	// Once: a later pass leaves them alone, and nothing was torn down.
	converge(t, hub, binds, store, box, s)
	if len(hub.TriggerUpdates) != 2 {
		t.Fatalf("trigger updates = %+v, want no second disable", hub.TriggerUpdates)
	}
	if len(hub.DeletedAgents) != 0 || len(hub.LLMUpdates) != 0 {
		t.Fatalf("deleted %v updated %v", hub.DeletedAgents, hub.LLMUpdates)
	}
	if b, _ := bindingFor(t, binds, "a-1"); b.LLM != "anthropic|m1|" {
		t.Errorf("llm = %q, want the dreamer's model recorded", b.LLM)
	}
}

func TestAdoptionSeedsSettingsAndTearsNothingDown(t *testing.T) {
	ctx := context.Background()
	binds := dreamStore(t)
	hub := boundHub(t, binds, 0, "")
	ss, err := settings.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	if err := setup.AdoptBindings(ctx, hub, binds, ss); err != nil {
		t.Fatal(err)
	}
	got, _ := ss.Get(ctx)
	if !got.DreamingOn || got.Provider != "anthropic" || got.Model != "m1" || got.KeySet() {
		t.Fatalf("settings = %+v, want dreaming on with the first dreamer's model and no key", got)
	}
	if len(hub.Writes) != 0 {
		t.Fatalf("writes = %v, want none", hub.Writes)
	}
	if all, _ := binds.All(ctx); len(all) != 2 {
		t.Fatalf("bindings = %+v", all)
	}

	// Settings that already name a provider are left alone.
	if _, err := ss.Update(ctx, "admin", func(s *settings.Settings) { s.DreamingOn, s.Model = false, "mine" }); err != nil {
		t.Fatal(err)
	}
	if err := setup.AdoptBindings(ctx, hub, binds, ss); err != nil {
		t.Fatal(err)
	}
	if got, _ := ss.Get(ctx); got.DreamingOn || got.Model != "mine" {
		t.Fatalf("settings = %+v, want untouched", got)
	}
}

func TestAdoptionWithoutBindingsSeedsNothing(t *testing.T) {
	ctx := context.Background()
	ss, err := settings.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	if err := setup.AdoptBindings(ctx, convergeHub(), dreamStore(t), ss); err != nil {
		t.Fatal(err)
	}
	if got, _ := ss.Get(ctx); got.DreamingOn || got.Provider != "" || !got.UpdatedAt.IsZero() {
		t.Fatalf("settings = %+v, want never written", got)
	}
}

func TestConvergeRollsBackOnTriggerFailure(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = hub.Agents[:1]
	store := wiredFor(t, hub)
	hub.CreateTriggerErr = setup.ServerErr()

	out := converge(t, hub, binds, store, box, dreamingOn(t, box))
	if statusOf(out, "a-1") != "failed" {
		t.Fatalf("outcomes = %+v", out)
	}
	if !slices.Equal(hub.DeletedAgents, []string{"agent-1"}) {
		t.Fatalf("deleted = %v, want the dreamer rolled back", hub.DeletedAgents)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("bindings = %+v", all)
	}
}

func TestConvergeNamesTheFixWhenTheHubRefuses(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = hub.Agents[:1]
	store := wiredFor(t, hub)
	hub.CreateAgentErr = setup.ForbiddenErr()

	out := converge(t, hub, binds, store, box, dreamingOn(t, box))
	if len(out) != 1 || out[0].Status != "failed" || !strings.Contains(out[0].Message, "agents:write") {
		t.Fatalf("outcomes = %+v", out)
	}
}

// captureLogs sends log and slog output to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevSlog := log.Writer(), slog.Default()
	log.SetOutput(&buf)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		slog.SetDefault(prevSlog)
	})
	return &buf
}

// keySeenHub records the key each dreamer write carried, then fails the write.
type keySeenHub struct {
	*setup.FakeHub
	seen []string
}

func (k *keySeenHub) CreateAgent(ctx context.Context, cred string, r setup.DreamerAgent) (string, error) {
	k.seen = append(k.seen, r.APIKey)
	return "", setup.ServerErr()
}

func (k *keySeenHub) UpdateDreamerLLM(ctx context.Context, cred, id string, r setup.DreamerAgent) error {
	k.seen = append(k.seen, r.APIKey)
	return setup.ForbiddenErr()
}

func TestConvergeNeverShowsTheKey(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, "stale")
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "a-3", Name: "Gamma", ImageID: "img-1", GroupID: "g-1"})
	store := wiredFor(t, hub)
	logs := captureLogs(t)
	k := &keySeenHub{FakeHub: hub}

	out := convergeWith(t, k, hub, binds, store, box, s)
	// The key was in play: opened and handed to the failing create and updates.
	if len(k.seen) != 3 || k.seen[0] != convergeKey {
		t.Fatalf("key handed to %d writes (%q), want 3", len(k.seen), k.seen)
	}
	if len(out) != 3 {
		t.Fatalf("outcomes = %+v", out)
	}
	for _, o := range out {
		if o.Status != "failed" || strings.Contains(o.Message, convergeKey) {
			t.Fatalf("outcome = %+v", o)
		}
	}
	if strings.Contains(logs.String(), convergeKey) {
		t.Fatalf("logs carry the key: %s", logs)
	}
}

func TestConvergeFailsOnAnUnreadableKey(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	store := wiredFor(t, hub)
	s := dreamingOn(t, box)
	s.KeyCipher = base64.StdEncoding.EncodeToString([]byte("tampered"))

	out := converge(t, hub, binds, store, box, s)
	if statusOf(out, "a-1") != "failed" || len(hub.Writes) != 0 {
		t.Fatalf("outcomes %+v writes %v", out, hub.Writes)
	}
}

func TestConvergeRollsBackOnBindFailure(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	// The fake hands out "agent-1" for the dreamer; a target with that id makes Bind
	// refuse (dreamer == target), which is the failure wanted after both creates.
	hub.Agents = hub.Agents[:1]
	hub.Agents[0].ID = "agent-1"
	store := wiredFor(t, hub)

	out := converge(t, hub, binds, store, box, dreamingOn(t, box))
	if statusOf(out, "agent-1") != "failed" || !slices.Equal(hub.DeletedAgents, []string{"agent-1"}) || !slices.Equal(hub.DeletedTriggers, []string{"cron-1"}) {
		t.Fatalf("outcomes %+v deleted agents %v triggers %v", out, hub.DeletedAgents, hub.DeletedTriggers)
	}
}

func TestConvergeWritesWithTheBackgroundCredential(t *testing.T) {
	hub, binds, box := convergeHub(), dreamStore(t), testBox(t)
	hub.Agents = hub.Agents[:1]
	rec := &credHub{FakeHub: hub}
	store := wiredFor(t, hub)
	agents, _ := hub.ListAgents(context.Background(), "x")
	setup.Converge(context.Background(), rec, binds, store, box, dreamingOn(t, box), agents, hub.Images, hub.Groups)
	if rec.agentCred != "bg-cred" || rec.triggerCred != "bg-cred" {
		t.Fatalf("creds = %q %q", rec.agentCred, rec.triggerCred)
	}
}

type credHub struct {
	*setup.FakeHub
	agentCred, triggerCred string
}

func (c *credHub) CreateAgent(ctx context.Context, cred string, r setup.DreamerAgent) (string, error) {
	c.agentCred = cred
	return c.FakeHub.CreateAgent(ctx, cred, r)
}

func (c *credHub) CreateCronTrigger(ctx context.Context, cred string, r setup.CronTrigger) (string, error) {
	c.triggerCred = cred
	return c.FakeHub.CreateCronTrigger(ctx, cred, r)
}

func TestAdoptionKeepsTheURLOnlyForCustom(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		llm     setup.AgentLLM
		wantURL string
	}{
		{setup.AgentLLM{Provider: "anthropic", Model: "m1", CustomURL: "https://stale.example"}, ""},
		{setup.AgentLLM{Provider: "custom", Model: "m9", CustomURL: "https://llm.example"}, "https://llm.example"},
	} {
		binds := dreamStore(t)
		hub := boundHub(t, binds, 0, "")
		for id := range hub.AgentLLMs {
			hub.AgentLLMs[id] = tc.llm
		}
		ss, err := settings.OpenStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ss.Close() })
		if err := setup.AdoptBindings(ctx, hub, binds, ss); err != nil {
			t.Fatal(err)
		}
		if got, _ := ss.Get(ctx); got.Provider != tc.llm.Provider || got.CustomURL != tc.wantURL {
			t.Errorf("%s: settings = %+v, want url %q", tc.llm.Provider, got, tc.wantURL)
		}
	}
}

func TestOutputLimitReachesExistingAndNewDreamers(t *testing.T) {
	binds, box := dreamStore(t), testBox(t)
	s := dreamingOn(t, box)
	hub := boundHub(t, binds, 1, "anthropic|m1|") // as recorded before the setting existed
	store := wiredFor(t, hub)
	if out := converge(t, hub, binds, store, box, s); len(out) != 0 {
		t.Fatalf("pass without a limit = %+v, want the old fingerprint to match", out)
	}

	s.MaxOutputTokens = 32768
	converge(t, hub, binds, store, box, s)
	if len(hub.LLMUpdates) != 2 {
		t.Fatalf("updates = %+v, want one per dreamer", hub.LLMUpdates)
	}
	for _, u := range hub.LLMUpdates {
		if u.Req.MaxOutputTokens != 32768 {
			t.Errorf("update = %+v, want the limit", u)
		}
	}
	if out := converge(t, hub, binds, store, box, s); len(out) != 0 {
		t.Errorf("second pass = %+v, want nothing", out)
	}

	binds2 := dreamStore(t)
	hub2 := convergeHub()
	converge(t, hub2, binds2, wiredFor(t, hub2), box, s)
	if len(hub2.CreatedAgents) == 0 {
		t.Fatal("no dreamer created")
	}
	for _, a := range hub2.CreatedAgents {
		if a.MaxOutputTokens != 32768 {
			t.Errorf("created %+v, want the limit", a)
		}
	}
}
