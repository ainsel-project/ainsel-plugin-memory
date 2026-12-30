package reconcile

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// autoFixture is a loop with memory_all as the case sets it, over agents in group g-1,
// each on an image of its own so a failure on one image is about one agent.
func autoFixture(t *testing.T, memoryAll bool, agents ...setup.AgentState) (*setup.FakeHub, *setup.Store, *settings.Store, Loop) {
	t.Helper()
	hub := &setup.FakeHub{Images: map[string]setup.ImageState{}, Groups: []string{"g-1"}, Cred: "bg-cred-distinct"}
	for _, a := range agents {
		if a.GroupID == "" {
			a.GroupID = "g-1"
		}
		hub.Agents = append(hub.Agents, a)
		if a.ImageID != "" {
			if _, ok := hub.Images[a.ImageID]; !ok && a.ImageID != "img-missing" {
				hub.Images[a.ImageID] = setup.ImageState{ID: a.ImageID}
			}
		}
	}
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	set, err := settings.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close() })
	if _, err := set.Update(context.Background(), "test", func(s *settings.Settings) { s.MemoryAll = memoryAll }); err != nil {
		t.Fatal(err)
	}
	return hub, store, set, Loop{Hub: hub, Store: store, Settings: set, Every: time.Hour}
}

func rowIDs(t *testing.T, store *setup.Store) []string {
	t.Helper()
	rows, err := store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.AgentID)
	}
	slices.Sort(ids)
	return ids
}

func TestAutoWireWiresEveryEligibleUnwiredAgent(t *testing.T) {
	hub, store, set, loop := autoFixture(t, true,
		setup.AgentState{ID: "a-ok", Name: "Ok", ImageID: "img-ok"},
		setup.AgentState{ID: "a-excl", Name: "Excl", ImageID: "img-excl"},
		setup.AgentState{ID: "a-mgd", Name: "Mgd", ImageID: "img-mgd", ManagedBy: "plugin-forgejo"},
	)
	if _, err := set.Update(context.Background(), "t", func(s *settings.Settings) { s.Excluded = []string{"a-excl"} }); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-ok"}) {
		t.Errorf("rows = %v, want only a-ok", got)
	}
	if !slices.Contains(hub.Writes, "update img-ok") {
		t.Errorf("writes = %v, want an update of img-ok", hub.Writes)
	}
	for _, w := range hub.Writes {
		if w == "update img-excl" || w == "update img-mgd" {
			t.Errorf("unexpected write %q", w)
		}
	}
	if !slices.Equal(hub.Assignments, []string{setup.SkillName + " a-ok"}) {
		t.Errorf("assignments = %v", hub.Assignments)
	}
	wantCreds := []string{
		"update img-ok bg-cred-distinct",
		"assign " + setup.SkillName + " a-ok bg-cred-distinct",
	}
	for _, w := range wantCreds {
		if !slices.Contains(hub.WriteCreds, w) {
			t.Errorf("write creds = %v, want %q", hub.WriteCreds, w)
		}
	}
}

func TestAutoWireOffDoesNothingNew(t *testing.T) {
	hub, store, _, loop := autoFixture(t, false,
		setup.AgentState{ID: "a-1", Name: "A", ImageID: "img-1", EnabledTools: []string{setup.ToolGrant}},
		setup.AgentState{ID: "a-2", Name: "B", ImageID: "img-2"},
	)
	if err := store.Save(context.Background(), setup.Install{
		AgentID: "a-1", AgentName: "A", GroupID: "g-1", ImageID: "img-1", AddedMCPServer: true, WiredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-1"}) {
		t.Errorf("rows = %v", got)
	}
	if !slices.Equal(hub.Writes, []string{"update img-1"}) {
		t.Errorf("writes = %v, want only the existing row reconciled", hub.Writes)
	}
}

// failingUpdateHub answers every image update with a conflict and counts the attempts.
type failingUpdateHub struct {
	*setup.FakeHub
	attempts int
}

func (h *failingUpdateHub) UpdateImage(ctx context.Context, cred, id string, m *[]string) error {
	h.attempts++
	return conflictErr{}
}

type conflictErr struct{}

func (conflictErr) Error() string { return "hub returned 409" }

func TestAutoWireRetriesAFailingAgentEachPassWithoutARow(t *testing.T) {
	hub, store, _, loop := autoFixture(t, true, setup.AgentState{ID: "a-1", Name: "A", ImageID: "img-1"})
	fh := &failingUpdateHub{FakeHub: hub}
	loop.Hub = fh
	for i := 0; i < 2; i++ {
		if err := loop.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if fh.attempts != 2 {
		t.Errorf("attempts = %d, want 2", fh.attempts)
	}
	if got := rowIDs(t, store); len(got) != 0 {
		t.Errorf("rows = %v, want none", got)
	}
}

func TestAutoWireSkipsAnAgentThatVanishesMidPass(t *testing.T) {
	_, store, _, loop := autoFixture(t, true,
		setup.AgentState{ID: "a-gone", Name: "G", ImageID: "img-missing"},
		setup.AgentState{ID: "a-ok", Name: "Ok", ImageID: "img-ok"},
	)
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-ok"}) {
		t.Errorf("rows = %v, want only a-ok", got)
	}
}

func TestReincludedAgentIsWiredNextPass(t *testing.T) {
	_, store, set, loop := autoFixture(t, true, setup.AgentState{ID: "a-1", Name: "A", ImageID: "img-1"})
	ctx := context.Background()
	if _, err := set.Update(ctx, "t", func(s *settings.Settings) { s.Excluded = []string{"a-1"} }); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); len(got) != 0 {
		t.Fatalf("rows = %v, want none while excluded", got)
	}
	if _, err := set.Update(ctx, "t", func(s *settings.Settings) { s.Excluded = nil }); err != nil {
		t.Fatal(err)
	}
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-1"}) {
		t.Errorf("rows = %v, want a-1 wired", got)
	}
}

func goneFixture(t *testing.T, rowGroup string) (*setup.FakeHub, *setup.Store, Loop) {
	t.Helper()
	hub, store, _, loop := autoFixture(t, false)
	hub.Images["img-1"] = setup.ImageState{ID: "img-1", MCPServers: []string{setup.MCPServerName}}
	hub.Agents = []setup.AgentState{{ID: "a-gone", ImageID: "img-1", GroupID: rowGroup}}
	hub.ConsoleDeleteAgent("a-gone")
	if err := store.Save(context.Background(), setup.Install{
		AgentID: "a-gone", AgentName: "Gone", GroupID: rowGroup, ImageID: "img-1", WiredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return hub, store, loop
}

func TestGoneAgentRowIsDropped(t *testing.T) {
	_, store, loop := goneFixture(t, "g-1")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); len(got) != 0 {
		t.Errorf("rows = %v, want the gone agent's row dropped", got)
	}
}

func TestGoneRuleDoesNotDropARowInARevokedGroup(t *testing.T) {
	_, store, loop := goneFixture(t, "g-revoked")
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-gone"}) {
		t.Errorf("rows = %v, want the row kept", got)
	}
}

func TestIncompleteListingDropsNothing(t *testing.T) {
	hub, store, loop := goneFixture(t, "g-1")
	hub.AgentListIncomplete = true
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rowIDs(t, store); !slices.Equal(got, []string{"a-gone"}) {
		t.Errorf("rows = %v, want the row kept", got)
	}
}

func TestIntervalIsFastWhileMemoryAllOn(t *testing.T) {
	ctx := context.Background()
	_, _, set, loop := autoFixture(t, true)
	if got := loop.interval(ctx); got != FastEvery {
		t.Errorf("memory_all on: %v, want %v", got, FastEvery)
	}
	if _, err := set.Update(ctx, "t", func(s *settings.Settings) { s.MemoryAll = false }); err != nil {
		t.Fatal(err)
	}
	loop.Every = 0
	if got := loop.interval(ctx); got != DefaultEvery {
		t.Errorf("memory_all off: %v, want %v", got, DefaultEvery)
	}
	if _, err := set.Update(ctx, "t", func(s *settings.Settings) { s.DreamingOn = true }); err != nil {
		t.Fatal(err)
	}
	if got := loop.interval(ctx); got != FastEvery {
		t.Errorf("dreaming on, no binding yet: %v, want %v", got, FastEvery)
	}
	_, _, bl := dreamFixture(t)
	bl.Every = 0
	if got := bl.interval(ctx); got != FastEvery {
		t.Errorf("with a binding: %v, want %v", got, FastEvery)
	}
}

type countingHub struct {
	*setup.FakeHub
	lists atomic.Int32
}

func (h *countingHub) ListAgentsComplete(ctx context.Context, cred string) ([]setup.AgentState, bool, error) {
	h.lists.Add(1)
	return h.FakeHub.ListAgentsComplete(ctx, cred)
}

func TestKickRunsAPassAtOnce(t *testing.T) {
	hub, _, _, loop := autoFixture(t, false)
	ch := &countingHub{FakeHub: hub}
	kick := make(chan struct{}, 1)
	loop.Hub, loop.Kick, loop.Every = ch, kick, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { loop.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(time.Second)
	for ch.lists.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	kick <- struct{}{}
	deadline = time.Now().Add(time.Second)
	for ch.lists.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := ch.lists.Load(); n < 2 {
		t.Errorf("listings = %d, want a second pass within 1s of the kick", n)
	}
}

// imageCountingHub counts GetImage calls per image.
type imageCountingHub struct {
	*setup.FakeHub
	reads map[string]int
}

func (h *imageCountingHub) GetImage(ctx context.Context, cred, id string) (setup.ImageState, error) {
	h.reads[id]++
	return h.FakeHub.GetImage(ctx, cred, id)
}

func TestAutoWireRecordsARowForAnAlreadyWiredAgent(t *testing.T) {
	hub, store, _, loop := autoFixture(t, true,
		setup.AgentState{ID: "a-1", Name: "A", ImageID: "img-1", Skills: []string{setup.SkillName}, EnabledTools: []string{setup.ToolGrant}},
	)
	hub.Images["img-1"] = setup.ImageState{ID: "img-1", MCPServers: []string{setup.MCPServerName}}
	ch := &imageCountingHub{FakeHub: hub, reads: map[string]int{}}
	loop.Hub = ch
	ctx := context.Background()
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].AgentID != "a-1" || rows[0].AddedMCPServer || rows[0].AddedSkill {
		t.Fatalf("rows = %+v, want one a-1 row claiming nothing", rows)
	}
	if len(hub.Writes) != 0 || len(hub.Assignments) != 0 {
		t.Errorf("writes = %v assignments = %v, want none", hub.Writes, hub.Assignments)
	}
	// The second pass reconciles the row (one image read) but does not auto-wire it
	// again (which would read the image for eligibility and again for the snapshot).
	ch.reads = map[string]int{}
	if err := loop.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if n := ch.reads["img-1"]; n != 1 {
		t.Errorf("image reads on the second pass = %d, want 1 (the reconcile only)", n)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("writes = %v, want none", hub.Writes)
	}
}

func TestAutoWireReadsNoImageForAnAgentRuledOutAlready(t *testing.T) {
	hub, store, set, loop := autoFixture(t, true,
		setup.AgentState{ID: "a-excl", Name: "Excl", ImageID: "img-excl"},
		setup.AgentState{ID: "a-mgd", Name: "Mgd", ImageID: "img-mgd", ManagedBy: "plugin-forgejo"},
		setup.AgentState{ID: "a-nogroup", Name: "NG", ImageID: "img-ng", GroupID: "g-other"},
	)
	if _, err := set.Update(context.Background(), "t", func(s *settings.Settings) { s.Excluded = []string{"a-excl"} }); err != nil {
		t.Fatal(err)
	}
	ch := &imageCountingHub{FakeHub: hub, reads: map[string]int{}}
	loop.Hub = ch
	if err := loop.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ch.reads) != 0 {
		t.Errorf("image reads = %v, want none", ch.reads)
	}
	if got := rowIDs(t, store); len(got) != 0 {
		t.Errorf("rows = %v, want none", got)
	}
}
