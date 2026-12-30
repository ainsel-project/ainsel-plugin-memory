package reconcile

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// dreamFixture is a loop over one healthy dreamer: target t-1, wired, dreamer d-1 holding
// the dreaming skill, and a live trigger. Dreaming is on with anthropic/m1 and no key, and
// the binding already carries that model, so a healthy pass has nothing to create or
// update. The target's image is fully wired, so the install half writes nothing either.
func dreamFixture(t *testing.T) (*setup.FakeHub, *dream.Store, Loop) {
	t.Helper()
	hub := &setup.FakeHub{
		Groups: []string{"g-1"},
		Agents: []setup.AgentState{
			{ID: "t-1", Name: "Target", GroupID: "g-1", ImageID: "img-1", EnabledTools: []string{setup.ToolGrant}},
			{ID: "d-1", Name: "Dreamer", GroupID: "g-1", ImageID: "img-1", Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy},
		},
		Images:    map[string]setup.ImageState{"img-1": {ID: "img-1", MCPServers: []string{setup.MCPServerName}}},
		Triggers:  map[string]bool{"cron-old": true},
		AgentLLMs: map[string]setup.AgentLLM{"d-1": {Provider: "anthropic", Model: "m1"}},
	}
	installs, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = installs.Close() })
	if err := installs.Save(context.Background(), setup.Install{AgentID: "t-1", GroupID: "g-1", ImageID: "img-1", WiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	binds, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = binds.Close() })
	set, err := settings.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close() })
	s, err := set.Update(context.Background(), "test", func(s *settings.Settings) {
		s.DreamingOn, s.Provider, s.Model = true, "anthropic", "m1"
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := binds.Bind(context.Background(), dream.Binding{
		Dreamer: "d-1", Target: "t-1", GroupID: "g-1", ImageID: "img-1", TriggerID: "cron-old",
		Drift: "stale drift", LLM: setup.LLMFingerprint(s),
	}); err != nil {
		t.Fatal(err)
	}
	return hub, binds, Loop{Hub: hub, Store: installs, Binds: binds, Settings: set, Every: time.Hour}
}

// withKey stores a sealed key in the loop's settings and gives the loop the Box.
func withKey(t *testing.T, loop *Loop) {
	t.Helper()
	box, err := secret.FromEnv(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	if err != nil {
		t.Fatal(err)
	}
	c, n, err := box.Seal("sk-loop-key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loop.Settings.Update(context.Background(), "test", func(s *settings.Settings) {
		s.KeyCipher, s.KeyNonce = c, n
	}); err != nil {
		t.Fatal(err)
	}
	loop.Box = box
}

func onlyBinding(t *testing.T, binds *dream.Store) dream.Binding {
	t.Helper()
	all, err := binds.All(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("bindings = %+v, err %v; want exactly one", all, err)
	}
	return all[0]
}

func TestDreamPassHealthyBindingIsClean(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}
	b := onlyBinding(t, binds)
	if b.Drift != "" || b.LastReconcile == nil {
		t.Errorf("binding = %+v, want clean drift and a stamp", b)
	}
}

func TestDreamPassTearsDownWhenTargetIsGone(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Agents = hub.Agents[1:] // target deleted
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hub.DeletedTriggers, []string{"cron-old"}) || !slices.Equal(hub.DeletedAgents, []string{"d-1"}) {
		t.Errorf("deleted triggers %v agents %v, want the dreamer's trigger and agent", hub.DeletedTriggers, hub.DeletedAgents)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Errorf("bindings = %+v, want the row removed", all)
	}
}

// A dreamer confirmed gone is replaced: its binding is torn down, and a fresh dreamer is
// made when there is a key to make it with.
func TestDreamPassReplacesAMissingDreamerOnlyWithAKey(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Agents = hub.Agents[:1] // dreamer deleted
	delete(hub.Triggers, "cron-old")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("bindings = %+v, want the dead binding gone", all)
	}
	if len(hub.CreatedAgents) != 0 {
		t.Fatalf("created %v without a key", hub.CreatedAgents)
	}

	withKey(t, &loop)
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	b := onlyBinding(t, binds)
	if b.Target != "t-1" || b.Dreamer != "agent-1" || len(hub.CreatedTriggers) != 1 || hub.CreatedTriggers[0].Enabled {
		t.Fatalf("binding %+v triggers %+v, want a fresh dreamer with a disabled trigger", b, hub.CreatedTriggers)
	}
}

func TestDreamPassRecreatesAMissingTrigger(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	delete(hub.Triggers, "cron-old")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := setup.CronTrigger{
		Name: setup.DreamTriggerName("t-1"), GroupID: "g-1", AgentRef: "d-1",
		Schedule: setup.PlaceholderSchedule, Prompt: setup.DreamPrompt, Enabled: false,
	}
	if len(hub.CreatedTriggers) != 1 || hub.CreatedTriggers[0] != want {
		t.Fatalf("created = %+v, want %+v", hub.CreatedTriggers, want)
	}
	b := onlyBinding(t, binds)
	if b.TriggerID != "cron-1" || b.Drift != "re-created the dream trigger" {
		t.Errorf("binding = %+v, want the new trigger id and the fixed drift text", b)
	}
	if b.ImageID != "img-1" || b.Target != "t-1" || b.GroupID != "g-1" {
		t.Errorf("binding = %+v, want other fields preserved", b)
	}
}

func TestDreamPassRegrantsAMissingSkill(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Agents[1].Skills = nil
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hub.Assignments, []string{setup.DreamSkillName + " d-1"}) {
		t.Errorf("assignments = %v", hub.Assignments)
	}
	if b := onlyBinding(t, binds); b.Drift != "re-granted the dreaming skill" {
		t.Errorf("drift = %q", b.Drift)
	}
}

func TestDreamPassJoinsCorrections(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Agents[1].Skills = nil
	delete(hub.Triggers, "cron-old")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := setup.JoinDrift([]string{"re-created the dream trigger", "re-granted the dreaming skill"})
	if b := onlyBinding(t, binds); b.Drift != want {
		t.Errorf("drift = %q, want %q", b.Drift, want)
	}
}

func TestDreamPassLeavesStatusWhenHubUnreachable(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Err = errors.New("hub down")
	_ = loop.Once(context.Background())
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want it untouched", b)
	}
	if len(hub.DeletedAgents) != 0 {
		t.Errorf("deleted %v, want nothing torn down on a failed list", hub.DeletedAgents)
	}
}

func TestDreamPassLeavesStatusWhenTriggerCannotBeChecked(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.TriggerExistsErr = setup.ServerErr()
	hub.Agents[1].Skills = nil
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want it untouched", b)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none from an unchecked binding", hub.Writes)
	}
}

func TestDreamPassResumesDisablingAndNeverOverwritesIt(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	ctx := context.Background()
	if err := binds.SetStatus(ctx, "d-1", time.Now(), dream.DisablingDrift); err != nil {
		t.Fatal(err)
	}
	// Everything a healthy pass would "correct" is also wrong, to prove it does not.
	hub.Agents[1].Skills = nil
	delete(hub.Triggers, "cron-old")
	hub.DeletedAgentsFail = true
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(hub.CreatedTriggers) != 0 || len(hub.Assignments) != 0 {
		t.Errorf("a disabling row was repaired: %v %v", hub.CreatedTriggers, hub.Assignments)
	}
	// Teardown failed this pass (agent delete refused): the mark must survive.
	if b := onlyBinding(t, binds); b.Drift != dream.DisablingDrift {
		t.Errorf("drift = %q, want %q kept", b.Drift, dream.DisablingDrift)
	}
	// A later pass with a working hub finishes the teardown.
	hub.DeletedAgentsFail = false
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(ctx); len(all) != 0 {
		t.Errorf("bindings = %+v, want the teardown finished", all)
	}
	if !slices.Contains(hub.DeletedAgents, "d-1") {
		t.Errorf("deleted agents = %v", hub.DeletedAgents)
	}
}

func TestDreamPassSkipsAGroupThePluginMayNotActFor(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.Groups = []string{"someone-else"}
	hub.Agents = hub.Agents[1:] // target gone too
	hub.Agents[0].Skills = nil
	delete(hub.Triggers, "cron-old")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none for a revoked group", hub.Writes)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want untouched", b)
	}
}

func TestDreamPassKeepsATargetThatIsOnlyMissingFromTheList(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.HiddenFromList = map[string]bool{"t-1": true}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want no teardown", hub.Writes)
	}
	if b := onlyBinding(t, binds); b.Drift != "" || b.LastReconcile == nil {
		t.Errorf("binding = %+v, want treated as present and clean", b)
	}
}

func TestDreamPassLeavesStatusWhenTargetCannotBeConfirmed(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.HiddenFromList = map[string]bool{"t-1": true}
	hub.AgentExistsErr = setup.ServerErr()
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v", hub.Writes)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want untouched", b)
	}
}

func TestDreamPassDoesNotCallAnUnlistedDreamerMissing(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.HiddenFromList = map[string]bool{"d-1": true}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := onlyBinding(t, binds); b.Dreamer != "d-1" || b.Drift != "" {
		t.Errorf("binding = %+v, want the dreamer treated as present", b)
	}
	hub.AgentExistsErr = setup.ServerErr()
	_ = binds.SetStatus(context.Background(), "d-1", time.Now(), "stale drift")
	_ = loop.Once(context.Background())
	if b := onlyBinding(t, binds); b.Drift != "stale drift" {
		t.Errorf("drift = %q, want unchanged when unconfirmable", b.Drift)
	}
	if len(hub.DeletedAgents) != 0 {
		t.Errorf("deleted %v", hub.DeletedAgents)
	}
}

// The real hub answers the plugin 403, not 404, for anything deleted through its API —
// the ownership row goes with the resource. The (b)–(e) tests below run on that.

// C1 (b): a trigger deleted in the console is re-created.
func TestDreamPassRecreatesATriggerDeletedInTheConsole(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.ConsoleDeleteTrigger("cron-old")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.CreatedTriggers) != 1 {
		t.Fatalf("created = %+v, want the trigger re-created", hub.CreatedTriggers)
	}
	if b := onlyBinding(t, binds); b.TriggerID != "cron-1" || b.Drift != "re-created the dream trigger" {
		t.Errorf("binding = %+v", b)
	}
}

// C1 (c): a target deleted in the console tears dreaming down.
func TestDreamPassTearsDownWhenTargetWasDeletedInTheConsole(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.ConsoleDeleteAgent("t-1")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hub.DeletedTriggers, []string{"cron-old"}) || !slices.Equal(hub.DeletedAgents, []string{"d-1"}) {
		t.Errorf("deleted triggers %v agents %v", hub.DeletedTriggers, hub.DeletedAgents)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Errorf("bindings = %+v, want the row removed", all)
	}
}

func TestDreamPassReplacesADreamerDeletedInTheConsole(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	withKey(t, &loop)
	hub.ConsoleDeleteAgent("d-1")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b := onlyBinding(t, binds); b.Dreamer != "agent-1" {
		t.Errorf("binding = %+v, want a fresh dreamer", b)
	}
	if !slices.Contains(hub.DeletedTriggers, "cron-old") {
		t.Errorf("deleted triggers %v, want the old trigger gone", hub.DeletedTriggers)
	}
}

// C1 (d): a 403 for a resource the plugin still lists is a refusal, not an absence.
func TestDreamPassLeavesARefusedButListedTriggerAlone(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.TriggerExistsErr = setup.ForbiddenErr() // GET refused, but cron-old is still listed
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want untouched", b)
	}
}

func TestDreamPassDoesNotTearDownARefusedButListedTarget(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	// The pass's read missed the target (a narrowed view), the direct GET is refused,
	// and the confirming listing still shows it.
	hub.HiddenFromList = map[string]bool{"t-1": true}
	loop.Hub = &listsTargetHub{FakeHub: hub}
	hub.AgentExistsErr = setup.ForbiddenErr()
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.DeletedAgents) != 0 || len(hub.DeletedTriggers) != 0 {
		t.Errorf("tore down: agents %v triggers %v", hub.DeletedAgents, hub.DeletedTriggers)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want untouched", b)
	}
}

// listsTargetHub's confirming listing shows every agent, hidden ones included.
// The pass's own listing is the narrowed one; only the listing made after a direct
// check (AgentExists) is the confirming one.
type listsTargetHub struct {
	*setup.FakeHub
	confirming bool
}

func (l *listsTargetHub) AgentExists(ctx context.Context, cred, id string) (bool, error) {
	l.confirming = true
	return l.FakeHub.AgentExists(ctx, cred, id)
}

func (l *listsTargetHub) ListAgentsComplete(ctx context.Context, cred string) ([]setup.AgentState, bool, error) {
	if !l.confirming {
		return l.FakeHub.ListAgentsComplete(ctx, cred)
	}
	return append([]setup.AgentState{}, l.Agents...), true, nil
}

// C1 (e): absent and refused, but the listing did not finish: no teardown.
func TestDreamPassDoesNotTearDownOnAnIncompleteListing(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	hub.ConsoleDeleteAgent("t-1")
	hub.AgentListIncomplete = true
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.DeletedAgents) != 0 || len(hub.DeletedTriggers) != 0 {
		t.Errorf("tore down: agents %v triggers %v", hub.DeletedAgents, hub.DeletedTriggers)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" || b.LastReconcile != nil {
		t.Errorf("binding = %+v, want untouched", b)
	}
}

// I6: a trigger the loop created but could not record is deleted again, not orphaned.
func TestDreamPassDeletesATriggerItCouldNotRecord(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	delete(hub.Triggers, "cron-old")
	// A disable races in between the check and the record: the row is marked disabling
	// after the pass read it, so SetTrigger refuses.
	loop.Hub = &markOnCreateHub{FakeHub: hub, binds: binds}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.CreatedTriggers) != 1 || !slices.Contains(hub.DeletedTriggers, "cron-1") {
		t.Fatalf("created %v deleted %v, want the new trigger deleted again", hub.CreatedTriggers, hub.DeletedTriggers)
	}
	if hub.Triggers["cron-1"] {
		t.Fatal("orphan trigger left on the hub")
	}
}

type markOnCreateHub struct {
	*setup.FakeHub
	binds *dream.Store
}

func (m *markOnCreateHub) CreateCronTrigger(ctx context.Context, cred string, req setup.CronTrigger) (string, error) {
	id, err := m.FakeHub.CreateCronTrigger(ctx, cred, req)
	if err == nil {
		_ = m.binds.SetStatus(ctx, req.AgentRef, time.Now(), dream.DisablingDrift)
	}
	return id, err
}

// The dream pass is Converge: a target ruled out by the settings loses its dreamer.
func TestDreamPassTearsDownWhenDreamingIsOff(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	if _, err := loop.Settings.Update(context.Background(), "test", func(s *settings.Settings) { s.DreamingOn = false }); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("bindings = %+v", all)
	}
	if !slices.Equal(hub.DeletedAgents, []string{"d-1"}) {
		t.Fatalf("deleted = %v", hub.DeletedAgents)
	}
}

func TestDreamPassCreatesADreamerForANewWiredAgent(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	withKey(t, &loop)
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "t-2", Name: "Second", GroupID: "g-1", ImageID: "img-1"})
	if err := loop.Store.Save(context.Background(), setup.Install{AgentID: "t-2", GroupID: "g-1", ImageID: "img-1", WiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	all, _ := binds.All(context.Background())
	if len(all) != 2 || all[1].Target != "t-2" {
		t.Fatalf("bindings = %+v, want a dreamer for t-2", all)
	}
}

// Settings with no provider while bindings exist are #33's: the pass adopts them before
// it converges, and never reads the empty settings as "dreaming off".
func TestDreamPassAdoptsUnadoptedBindings(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	if _, err := loop.Settings.Update(context.Background(), "test", func(s *settings.Settings) {
		s.DreamingOn, s.Provider, s.Model = false, "", ""
	}); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.DeletedAgents) != 0 {
		t.Fatalf("deleted %v during adoption", hub.DeletedAgents)
	}
	s, _ := loop.Settings.Get(context.Background())
	if !s.DreamingOn || s.Provider != "anthropic" {
		t.Fatalf("settings = %+v, want adopted", s)
	}
	onlyBinding(t, binds)
}

func TestDreamPassSkipsWhenAdoptionFails(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	if _, err := loop.Settings.Update(context.Background(), "test", func(s *settings.Settings) {
		s.DreamingOn, s.Provider, s.Model = false, "", ""
	}); err != nil {
		t.Fatal(err)
	}
	hub.GetAgentLLMErr = setup.ServerErr()
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Fatalf("writes = %v, want none while unadopted", hub.Writes)
	}
	if b := onlyBinding(t, binds); b.Drift != "stale drift" {
		t.Fatalf("binding = %+v, want untouched", b)
	}
}

// With no settings store the pass cannot know whether dreaming is on, so it leaves the
// bindings alone rather than read that as off.
func TestDreamPassNeedsTheSettings(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	loop.Settings = nil
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Fatalf("writes = %v", hub.Writes)
	}
	onlyBinding(t, binds)
}

// While adoption fails nothing is converged, but a teardown already begun is finished.
func TestDreamPassResumesDisablingWhileAdoptionFails(t *testing.T) {
	hub, binds, loop := dreamFixture(t)
	ctx := context.Background()
	if _, err := loop.Settings.Update(ctx, "test", func(s *settings.Settings) {
		s.DreamingOn, s.Provider, s.Model = false, "", ""
	}); err != nil {
		t.Fatal(err)
	}
	// A second, live binding keeps adoption wanted; its dreamer's model cannot be read.
	hub.Agents = append(hub.Agents,
		setup.AgentState{ID: "t-2", Name: "Second", GroupID: "g-1", ImageID: "img-1"},
		setup.AgentState{ID: "d-2", Name: "Dreamer 2", GroupID: "g-1", ImageID: "img-1", Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy})
	hub.Triggers["cron-2"] = true
	if err := binds.Bind(ctx, dream.Binding{Dreamer: "d-2", Target: "t-2", GroupID: "g-1", TriggerID: "cron-2"}); err != nil {
		t.Fatal(err)
	}
	if err := binds.SetStatus(ctx, "d-1", time.Now(), dream.DisablingDrift); err != nil {
		t.Fatal(err)
	}
	hub.GetAgentLLMErr = setup.ServerErr()

	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hub.DeletedAgents, []string{"d-1"}) {
		t.Fatalf("deleted = %v, want only the disabling dreamer", hub.DeletedAgents)
	}
	if b := onlyBinding(t, binds); b.Dreamer != "d-2" {
		t.Fatalf("binding = %+v, want the live one kept", b)
	}
}

// A loop pass whose dreamer writes fail never logs the key.
func TestDreamPassNeverLogsTheKey(t *testing.T) {
	hub, _, loop := dreamFixture(t)
	withKey(t, &loop)
	if _, err := loop.Settings.Update(context.Background(), "test", func(s *settings.Settings) { s.Model = "m2" }); err != nil {
		t.Fatal(err)
	}
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "t-2", Name: "Second", GroupID: "g-1", ImageID: "img-1"})
	if err := loop.Store.Save(context.Background(), setup.Install{AgentID: "t-2", GroupID: "g-1", ImageID: "img-1", WiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	hub.CreateTriggerErr = setup.ServerErr()
	hub.DeletedAgentsFail = true
	hub.UpdateLLMFailNext = 1

	var buf bytes.Buffer
	prevOut, prevSlog := log.Writer(), slog.Default()
	log.SetOutput(&buf)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer func() { log.SetOutput(prevOut); slog.SetDefault(prevSlog) }()

	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hub.LLMUpdateAttempts != 1 || len(hub.CreatedAgents) != 1 {
		t.Fatalf("attempts %d creates %d, want the key-bearing writes made", hub.LLMUpdateAttempts, len(hub.CreatedAgents))
	}
	if !strings.Contains(buf.String(), "reconcile: dreaming") {
		t.Fatalf("no dreaming log captured: %s", buf.String())
	}
	if strings.Contains(buf.String(), "sk-loop-key") {
		t.Fatalf("logs carry the key: %s", buf.String())
	}
}

func TestPassSnapshotsMemoryCountsAndRecalls(t *testing.T) {
	_, _, loop := dreamFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("user_id") != "t-1" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"m1","memory":"a"},{"id":"m2","memory":"b"},{"id":"m3","memory":"c"}]}`))
	}))
	defer srv.Close()
	act, err := activity.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = act.Close() }()
	ctx := context.Background()
	now := time.Now()
	if err := act.RecordRecalls(ctx, []activity.Recall{
		{Agent: "t-1", MemoryID: "m1", At: now.Add(-time.Hour)},
		{Agent: "t-1", MemoryID: "m2", At: now.AddDate(0, 0, -45)}, // too old to count
	}); err != nil {
		t.Fatal(err)
	}
	loop.Mem, loop.Act = mem0.New(srv.URL, "", nil), act
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	pts, err := act.MemoryCounts(ctx, "t-1", now.Add(-time.Minute))
	if err != nil || len(pts) != 1 || pts[0].N != 3 || pts[0].Recalled30 != 1 {
		t.Fatalf("points = %+v, err %v; want one with n=3 recalled30=1", pts, err)
	}
}

func TestPassWithoutMem0TakesNoSnapshot(t *testing.T) {
	_, _, loop := dreamFixture(t)
	act, err := activity.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = act.Close() }()
	loop.Act = act
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pts, _ := act.MemoryCounts(context.Background(), "t-1", time.Unix(0, 0)); len(pts) != 0 {
		t.Errorf("points = %+v, want none", pts)
	}
}

func twoInstallLoop(t *testing.T) (Loop, *activity.Store, *int) {
	t.Helper()
	hub, _, loop := dreamFixture(t)
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "t-2", Name: "Target 2", GroupID: "g-1", ImageID: "img-1"})
	if err := loop.Store.Save(context.Background(), setup.Install{AgentID: "t-2", GroupID: "g-1", ImageID: "img-1", WiredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("user_id") == "t-1" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"m1","memory":"a"}]}`))
	}))
	t.Cleanup(srv.Close)
	act, err := activity.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = act.Close() })
	loop.Mem, loop.Act = mem0.New(srv.URL, "", nil), act
	return loop, act, &calls
}

func TestFailedListSkipsOnlyThatAgent(t *testing.T) {
	loop, act, _ := twoInstallLoop(t)
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	lt, _ := act.LatestCountTimes(context.Background())
	if _, ok := lt["t-1"]; ok || lt["t-2"].IsZero() {
		t.Errorf("latest = %v; want only t-2 snapshotted", lt)
	}
}

func TestSnapshotsAreThrottledToOnePerHour(t *testing.T) {
	loop, act, _ := twoInstallLoop(t)
	ctx := context.Background()
	at := time.Now()
	loop.Now = func() time.Time { return at }
	pass := func() {
		if err := loop.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows := func() int {
		pts, _ := act.MemoryCounts(ctx, "t-2", time.Unix(0, 0))
		return len(pts)
	}
	pass()
	at = at.Add(2 * time.Minute)
	pass()
	if rows() != 1 {
		t.Fatalf("two passes 2 minutes apart wrote %d rows, want 1", rows())
	}
	at = at.Add(time.Hour)
	pass()
	if rows() != 2 {
		t.Fatalf("a pass after an hour: rows = %d, want 2", rows())
	}
}
