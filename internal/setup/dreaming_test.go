package setup_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

func dreamHub() *setup.FakeHub {
	return &setup.FakeHub{
		Agents: []setup.AgentState{{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"}},
		Images: map[string]setup.ImageState{"img-1": {
			ID: "img-1", MCPServers: []string{"other"},
			Tools: []setup.ImageTool{
				{Name: "mcp__plugin-memory__add_memory", Enabled: true},
				{Name: "mcp__plugin-memory__get_dream_context"},
				{Name: "mcp__plugin-memory__list_dream_memories"},
				{Name: "mcp__plugin-memory__update_memory"},
				{Name: "mcp__plugin-memory__merge_memories"},
				{Name: "mcp__plugin-memory__delete_memories"},
				{Name: "unrelated", Enabled: false},
			},
		}},
		Groups: []string{"g-1"},
		Cred:   "bg-cred",
	}
}

func dreamStore(t *testing.T) *dream.Store {
	t.Helper()
	s, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestDisableUnbindsThenDeletesTriggerThenAgent(t *testing.T) {
	hub, binds := dreamHub(), dreamStore(t)
	bindDreamer(t, hub, binds)
	n := len(hub.Writes)
	if err := setup.DisableDreaming(context.Background(), hub, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if got := hub.Writes[n:]; !slices.Equal(got, []string{"delete-trigger cron-1", "delete-agent agent-1"}) {
		t.Fatalf("calls = %v", got)
	}
	if _, ok, _ := binds.DreamerOf(context.Background(), "a-1"); ok {
		t.Fatal("still bound")
	}
}

func TestDisableToleratesGoneResources(t *testing.T) {
	hub, binds := dreamHub(), dreamStore(t)
	// no binding at all: nothing to do
	if err := setup.DisableDreaming(context.Background(), hub, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if len(hub.Writes) != 0 {
		t.Fatalf("writes = %v", hub.Writes)
	}
}

// markCheckHub records whether the binding was already refused by TargetOf when each
// hub delete ran, and can fail or 404 either delete.
type markCheckHub struct {
	*setup.FakeHub
	binds                          *dream.Store
	dreamer                        string
	markedAtTrigger, markedAtAgent bool
	triggerErr, agentErr           error
}

func (m *markCheckHub) marked(ctx context.Context) bool {
	_, ok, _ := m.binds.TargetOf(ctx, m.dreamer)
	return !ok
}
func (m *markCheckHub) DeleteCronTrigger(ctx context.Context, c, id string) error {
	m.markedAtTrigger = m.marked(ctx)
	if m.triggerErr != nil {
		return m.triggerErr
	}
	return m.FakeHub.DeleteCronTrigger(ctx, c, id)
}
func (m *markCheckHub) DeleteAgent(ctx context.Context, c, id string) error {
	m.markedAtAgent = m.marked(ctx)
	if m.agentErr != nil {
		return m.agentErr
	}
	return m.FakeHub.DeleteAgent(ctx, c, id)
}

// bindDreamer gives a-1 a dreamer, agent-1, with a live trigger, cron-1, as Converge
// would have made them.
func bindDreamer(t *testing.T, hub *setup.FakeHub, binds *dream.Store) {
	t.Helper()
	hub.Agents = append(hub.Agents, setup.AgentState{ID: "agent-1", Name: "Dreamer for Alpha", ImageID: "img-1", GroupID: "g-1",
		Skills: []string{setup.DreamSkillName}, ManagedBy: setup.ManagedBy})
	hub.Triggers = map[string]bool{"cron-1": true}
	if err := binds.Bind(context.Background(), dream.Binding{
		Dreamer: "agent-1", Target: "a-1", GroupID: "g-1", ImageID: "img-1", TriggerID: "cron-1",
	}); err != nil {
		t.Fatal(err)
	}
}

func enabledFixture(t *testing.T) (*markCheckHub, *dream.Store) {
	hub, binds := dreamHub(), dreamStore(t)
	bindDreamer(t, hub, binds)
	return &markCheckHub{FakeHub: hub, binds: binds, dreamer: "agent-1"}, binds
}

func TestDisableMarksBeforeAnyHubDelete(t *testing.T) {
	m, binds := enabledFixture(t)
	if err := setup.DisableDreaming(context.Background(), m, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if !m.markedAtTrigger || !m.markedAtAgent {
		t.Fatalf("not marked before deletes: trigger=%v agent=%v", m.markedAtTrigger, m.markedAtAgent)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("row left: %+v", all)
	}
}

func TestDisableCountsNotFoundAsDone(t *testing.T) {
	m, binds := enabledFixture(t)
	m.triggerErr, m.agentErr = setup.GoneErr("t"), setup.GoneErr("a")
	if err := setup.DisableDreaming(context.Background(), m, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("row left: %+v", all)
	}
}

func TestDisableFailureLeavesMarkedRowAndResumes(t *testing.T) {
	m, binds := enabledFixture(t)
	ctx := context.Background()
	m.agentErr = errors.New("hub down")
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err == nil {
		t.Fatal("want error")
	}
	all, _ := binds.All(ctx)
	if len(all) != 1 || all[0].Drift != dream.DisablingDrift {
		t.Fatalf("rows = %+v", all)
	}
	if _, ok, _ := binds.TargetOf(ctx, "agent-1"); ok {
		t.Fatal("dream tools would still answer")
	}
	m.agentErr = nil
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(ctx); len(all) != 0 {
		t.Fatalf("rows = %+v", all)
	}
}

// C1 (a): the real hub answers 403, not 404, for a trigger the plugin already deleted,
// so a retried teardown must not ask to delete it again.
func TestDisableRetryDoesNotDeleteTheTriggerAgain(t *testing.T) {
	m, binds := enabledFixture(t)
	ctx := context.Background()
	m.agentErr = errors.New("hub down")
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err == nil {
		t.Fatal("want error")
	}
	all, _ := binds.All(ctx)
	if len(all) != 1 || all[0].Drift != dream.DisablingDrift || all[0].TriggerID != "" {
		t.Fatalf("rows = %+v, want the disabling row with its trigger cleared", all)
	}
	m.agentErr = nil
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !slices.Equal(m.DeletedTriggers, []string{"cron-1"}) {
		t.Fatalf("trigger deletes = %v, want exactly one", m.DeletedTriggers)
	}
	if all, _ := binds.All(ctx); len(all) != 0 {
		t.Fatalf("rows = %+v", all)
	}
}

func TestDisableFinishesWhenBothWereDeletedInTheConsole(t *testing.T) {
	m, binds := enabledFixture(t)
	m.ConsoleDeleteTrigger("cron-1")
	m.ConsoleDeleteAgent("agent-1")
	if err := setup.DisableDreaming(context.Background(), m, binds, "a-1"); err != nil {
		t.Fatal(err)
	}
	if all, _ := binds.All(context.Background()); len(all) != 0 {
		t.Fatalf("rows = %+v", all)
	}
}

func TestDisableStopsOnARefusalForAResourceStillListed(t *testing.T) {
	ctx := context.Background()
	m, binds := enabledFixture(t)
	m.triggerErr = setup.ForbiddenErr() // refused, but the trigger is still there
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err == nil {
		t.Fatal("want error")
	}
	all, _ := binds.All(ctx)
	if len(all) != 1 || all[0].TriggerID != "cron-1" || all[0].Drift != dream.DisablingDrift {
		t.Fatalf("rows = %+v, want the marked row with its trigger", all)
	}
	if len(m.DeletedAgents) != 0 {
		t.Fatalf("agent deleted after an unconfirmed trigger: %v", m.DeletedAgents)
	}

	m.triggerErr, m.agentErr = nil, setup.ForbiddenErr() // dreamer refused, still listed
	if err := setup.DisableDreaming(ctx, m, binds, "a-1"); err == nil {
		t.Fatal("want error")
	}
	if all, _ := binds.All(ctx); len(all) != 1 {
		t.Fatalf("rows = %+v, want the row kept", all)
	}
}

// wiredFor gives every agent the hub lists an install row, so a test about dreaming
// starts from targets the wizard has wired.
func wiredFor(t *testing.T, h setup.Hub) *setup.Store {
	t.Helper()
	s, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	agents, err := h.ListAgents(context.Background(), "admin")
	if err != nil {
		return s
	}
	for _, a := range agents {
		if err := s.Save(context.Background(), setup.Install{AgentID: a.ID, GroupID: a.GroupID, ImageID: a.ImageID}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
