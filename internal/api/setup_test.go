package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
)

// adminContext is what the hub writes for a site administrator's request — the only
// caller the setup routes answer. The group role rides along because the plan checks
// writability from it.
var adminContext = contextFor(hub.Caller{
	PluginID: "memory", Kind: "user", Sub: "u-admin", Username: "admin", IsAdmin: true,
	Groups: []hub.Group{{ID: "g-1", Name: "Editors", Role: "owner"}},
})

var plainContext = contextFor(hub.Caller{
	PluginID: "memory", Kind: "user", Sub: "u-op", Username: "op",
	Groups: []hub.Group{{ID: "g-1", Name: "Editors", Role: "reader"}},
})

// adminNoGroupsContext is a site administrator whose role list names no group — the
// case the hub accepts (admins may write everywhere) and the plan used to refuse.
var adminNoGroupsContext = contextFor(hub.Caller{
	PluginID: "memory", Kind: "user", Sub: "u-root", Username: "root", IsAdmin: true,
})

func newSetupAPI(t *testing.T, h setup.Hub) (http.Handler, *setup.Store) {
	t.Helper()
	handler, store, _ := newSetupAPIWithBinds(t, h)
	return handler, store
}

// newSetupAPIWithBinds is newSetupAPI with the dream bindings in hand.
func newSetupAPIWithBinds(t *testing.T, h setup.Hub) (http.Handler, *setup.Store, *dream.Store) {
	t.Helper()
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	binds, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("dream.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = binds.Close() })
	return NewSetup(h, store, binds, nil, nil, nil), store, binds
}

func setupGet(t *testing.T, h http.Handler, path, credential, caller string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if credential != "" {
		req.Header.Set(callerHeader, credential)
	}
	if caller != "" {
		req.Header.Set(contextHead, caller)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func setupPost(t *testing.T, h http.Handler, path, body, credential, caller string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if credential != "" {
		req.Header.Set(callerHeader, credential)
	}
	if caller != "" {
		req.Header.Set(contextHead, caller)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func setupHub() *setup.FakeHub {
	return &setup.FakeHub{
		Agents: []setup.AgentState{{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"}},
		Images: map[string]setup.ImageState{"img-1": {ID: "img-1", DisplayName: "base"}},
		Groups: []string{"g-1"},
	}
}

// TestSetupRoutesRefuseEveryoneButAnAdminUser is the gate, route by route: no
// credential is a 401 — these routes write other people's agents' images, and the
// plugin's own identity is never the answer — and a caller who is not a user's admin
// is a 403, whether they are a plain user, an agent, or nobody at all.
func TestSetupRoutesRefuseEveryoneButAnAdminUser(t *testing.T) {
	h, _ := newSetupAPI(t, setupHub())

	routes := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/setup/options"},
		{http.MethodGet, "/api/setup/installs"},
		{http.MethodPost, "/api/setup/plan"},
		{http.MethodPost, "/api/setup/apply"},
	}
	for _, rt := range routes {
		rec := setupPost(t, h, rt.path, `{"agentIds":["a-1"]}`, "", adminContext)
		if rt.method == http.MethodGet {
			rec = setupGet(t, h, rt.path, "", adminContext)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a credential = %d, want 401", rt.method, rt.path, rec.Code)
		}

		rec = setupPost(t, h, rt.path, `{"agentIds":["a-1"]}`, callerToken, "")
		if rt.method == http.MethodGet {
			rec = setupGet(t, h, rt.path, callerToken, "")
		}
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s with no caller = %d, want 403", rt.method, rt.path, rec.Code)
		}
	}

	// A plain user and an agent-kind admin, both refused.
	for _, caller := range []string{plainContext, contextFor(hub.Caller{Kind: "agent", IsAdmin: true})} {
		rec := setupGet(t, h, "/api/setup/options", callerToken, caller)
		if rec.Code != http.StatusForbidden {
			t.Errorf("caller %q = %d, want 403", caller[:12], rec.Code)
		}
	}
}

// TestSetupOptionsShowsThePickList is the wizard's first screen in one read: the
// agents with their image and group, the plugin's group access, and which agents
// already have a row.
func TestSetupOptionsShowsThePickList(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)
	ctx := t.Context()

	if err := store.Save(ctx, setup.Install{AgentID: "a-1", GroupID: "g-1", ImageID: "img-1"}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rec := setupGet(t, h, "/api/setup/options", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Agents []struct {
			ID        string `json:"id"`
			ImageID   string `json:"imageId"`
			GroupID   string `json:"groupId"`
			Installed bool   `json:"installed"`
		} `json:"agents"`
		PluginGroups []string `json:"pluginGroups"`
		Installs     []struct {
			AgentID string `json:"agentId"`
		} `json:"installs"`
	}
	decode(t, rec, &body)
	if len(body.Agents) != 1 || body.Agents[0].ID != "a-1" || !body.Agents[0].Installed {
		t.Errorf("agents = %+v, want a-1 marked installed", body.Agents)
	}
	if len(body.PluginGroups) != 1 || body.PluginGroups[0] != "g-1" {
		t.Errorf("pluginGroups = %v", body.PluginGroups)
	}
	if len(body.Installs) != 1 || body.Installs[0].AgentID != "a-1" {
		t.Errorf("installs = %+v", body.Installs)
	}
}

// TestSetupOptionsListsOnlyThePluginsGroups is the pre-filter: the picker answers
// only agents in a group the plugin may act for, so the operator cannot pick one the
// plan must block. An agent in a group the plugin cannot act for, and an agent with
// no group at all, are dropped; a wired agent in a revoked group leaves the picker
// but stays in the installs table, so Remove stays available for it.
func TestSetupOptionsListsOnlyThePluginsGroups(t *testing.T) {
	hub := setupHub()
	hub.Agents = []setup.AgentState{
		{ID: "a-1", Name: "Alpha", ImageID: "img-1", GroupID: "g-1"}, // granted group
		{ID: "a-2", Name: "Beta", ImageID: "img-1", GroupID: "g-2"},  // group not granted
		{ID: "a-3", Name: "Gamma", ImageID: "img-1", GroupID: ""},    // no group at all
		{ID: "a-4", Name: "Delta", ImageID: "img-1", GroupID: "g-2"}, // wired, group since revoked
	}
	hub.Groups = []string{"g-1"}
	h, store := newSetupAPI(t, hub)
	ctx := t.Context()

	if err := store.Save(ctx, setup.Install{AgentID: "a-4", GroupID: "g-2", ImageID: "img-1"}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rec := setupGet(t, h, "/api/setup/options", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Agents []struct {
			ID string `json:"id"`
		} `json:"agents"`
		PluginGroups []string `json:"pluginGroups"`
		Installs     []struct {
			AgentID string `json:"agentId"`
		} `json:"installs"`
	}
	decode(t, rec, &body)

	if len(body.Agents) != 1 || body.Agents[0].ID != "a-1" {
		t.Errorf("agents = %+v, want only a-1 (the agent in a group the plugin may act for)", body.Agents)
	}
	if len(body.PluginGroups) != 1 || body.PluginGroups[0] != "g-1" {
		t.Errorf("pluginGroups = %v, want it still in the response", body.PluginGroups)
	}
	if len(body.Installs) != 1 || body.Installs[0].AgentID != "a-4" {
		t.Errorf("installs = %+v, want the wired agent in the revoked group to stay listed", body.Installs)
	}
}

// TestSetupPlanWritesNothing is the preview's whole contract: the plan route answers
// with the ops an apply would make, and the hub saw no write on the way.
func TestSetupPlanWritesNothing(t *testing.T) {
	hub := setupHub()
	h, _ := newSetupAPI(t, hub)

	rec := setupPost(t, h, "/api/setup/plan", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var res setup.Result
	decode(t, rec, &res)
	if len(res.Ops) != 3 || !res.Allowed() {
		t.Fatalf("plan = %+v, want three ops and no blocking", res)
	}
	if len(hub.Writes) != 0 {
		t.Errorf("the preview wrote %v, want nothing", hub.Writes)
	}
}

// TestSetupPlanRefusesAnEmptyPick keeps "apply nothing" from being a silent success:
// a request with no agents is a UI that lost the selection, and it reads as a 400.
func TestSetupPlanRefusesAnEmptyPick(t *testing.T) {
	h, _ := newSetupAPI(t, setupHub())

	rec := setupPost(t, h, "/api/setup/plan", `{"agentIds":[]}`, callerToken, adminContext)
	wantError(t, rec, http.StatusBadRequest, "at least one agent is required")
}

// TestSetupPlanShowsTheBlockWithItsFix keeps the block readable: the preview answers
// 200 with the blocking verdict — the wizard shows it — and the message names the
// admin action that clears it. It is the apply that refuses with a 400.
func TestSetupPlanShowsTheBlockWithItsFix(t *testing.T) {
	hub := setupHub()
	hub.Groups = nil // the plugin may not act for any group
	h, _ := newSetupAPI(t, hub)

	rec := setupPost(t, h, "/api/setup/plan", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var res setup.Result
	decode(t, rec, &res)
	if res.Allowed() || len(res.Verdict.Blocking) != 1 {
		t.Fatalf("plan = %+v, want one blocking", res)
	}
	if !strings.Contains(res.Verdict.Blocking[0], "Group Access") {
		t.Errorf("block %q does not name the fix", res.Verdict.Blocking[0])
	}
}

// TestSetupAdminWithNoGroupRoleCanPlanAndApply is the issue's case at the route: a
// site administrator with no group role in the caller context must see a plan with
// nothing blocking, and an apply that writes — the hub grants admins write, so the
// gate must not refuse exactly that caller.
func TestSetupAdminWithNoGroupRoleCanPlanAndApply(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)

	rec := setupPost(t, h, "/api/setup/plan", `{"agentIds":["a-1"]}`, callerToken, adminNoGroupsContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("plan status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var res setup.Result
	decode(t, rec, &res)
	if !res.Allowed() || len(res.Ops) != 3 {
		t.Fatalf("plan = %+v, want three ops and no blocking", res)
	}

	rec = setupPost(t, h, "/api/setup/apply", `{"agentIds":["a-1"]}`, callerToken, adminNoGroupsContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if len(hub.Writes) == 0 {
		t.Error("the admin's apply wrote nothing")
	}
	if row, _ := store.Get(t.Context(), "a-1"); row.AgentID == "" {
		t.Error("no install row after the admin's apply")
	}
}

// TestSetupApplyThenPlanIsEmpty is the round trip the wizard lives for: apply writes,
// and the same plan afterwards has nothing left to do — the preview and the apply are
// the same function, so this is the whole promise at once.
func TestSetupApplyThenPlanIsEmpty(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)

	rec := setupPost(t, h, "/api/setup/apply", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("apply status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var applied struct {
		Ops      []setup.Op      `json:"ops"`
		Outcomes []setup.Outcome `json:"outcomes"`
	}
	decode(t, rec, &applied)
	if len(applied.Ops) != 3 || len(applied.Outcomes) != 1 || applied.Outcomes[0].Error != "" {
		t.Fatalf("apply = %+v", applied)
	}
	if row, _ := store.Get(t.Context(), "a-1"); row.AgentID == "" {
		t.Fatal("no install row after a successful apply")
	}

	rec = setupPost(t, h, "/api/setup/plan", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	var res setup.Result
	decode(t, rec, &res)
	if len(res.Ops) != 0 {
		t.Errorf("plan after apply = %+v, want nothing left to do", res.Ops)
	}
}

// TestSetupApplyBlockedWritesNothing is the batch refusal at the route: the 400 names
// the reason, and the hub saw no write.
func TestSetupApplyBlockedWritesNothing(t *testing.T) {
	hub := setupHub()
	hub.Groups = nil
	h, _ := newSetupAPI(t, hub)

	rec := setupPost(t, h, "/api/setup/apply", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if len(hub.Writes) != 0 {
		t.Errorf("a blocked apply wrote %v, want nothing", hub.Writes)
	}
}

// TestSetupRepairOfAnUnwiredAgentIs404 keeps the repair button honest: it repairs a
// wiring that exists, and an agent this plugin never wired is the 404 it is — not a
// fresh wire wearing the repair's clothes.
func TestSetupRepairOfAnUnwiredAgentIs404(t *testing.T) {
	h, _ := newSetupAPI(t, setupHub())

	rec := setupPost(t, h, "/api/setup/installs/a-1/repair", "", callerToken, adminContext)
	wantError(t, rec, http.StatusNotFound, "no install for this agent")
}

// TestSetupRepairRewiresDrift is the button's purpose: the row exists, the image has
// drifted, and the repair puts the rows back.
func TestSetupRepairRewiresDrift(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)
	ctx := t.Context()

	// Wire it, then drift the image.
	if _, _, err := setup.Apply(ctx, hub, store, callerToken, setup.Input{AgentIDs: []string{"a-1"}}, []string{"g-1"}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	img := hub.Images["img-1"]
	img.MCPServers = nil
	hub.Images["img-1"] = img
	hub.Agents[0].Skills = nil
	writesBefore := len(hub.Writes)

	rec := setupPost(t, h, "/api/setup/installs/a-1/repair", "", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("repair status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if len(hub.Writes) == writesBefore {
		t.Error("the repair wrote nothing over real drift")
	}
}

// TestSetupRepairOfAWiredAgentInARevokedGroupStillPlansTheBlock is the defense in
// depth behind the picker's filter: a wired agent whose group grant was revoked is
// gone from the picker, but its row's repair still reads fresh and answers the plan's
// block with its fix, rather than writing on a stale grant.
func TestSetupRepairOfAWiredAgentInARevokedGroupStillPlansTheBlock(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)
	ctx := t.Context()

	if err := store.Save(ctx, setup.Install{AgentID: "a-1", GroupID: "g-1", ImageID: "img-1"}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	hub.Groups = nil // the grant is revoked after the wiring

	rec := setupPost(t, h, "/api/setup/installs/a-1/repair", "", callerToken, adminContext)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("repair status %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Group Access") {
		t.Errorf("block %q does not name the fix", rec.Body.String())
	}
	if len(hub.Writes) != 0 {
		t.Errorf("a blocked repair wrote %v, want nothing", hub.Writes)
	}
}

// TestSetupRemoveTakesBackTheWiring is the round trip closed: apply wires, remove
// unwires, and the row is gone.
func TestSetupRemoveTakesBackTheWiring(t *testing.T) {
	hub := setupHub()
	h, store := newSetupAPI(t, hub)
	ctx := t.Context()

	if _, _, err := setup.Apply(ctx, hub, store, callerToken, setup.Input{AgentIDs: []string{"a-1"}}, []string{"g-1"}, false); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	rec := setupPost(t, h, "/api/setup/installs/a-1/remove", "", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove status %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var body struct {
		Removed  bool     `json:"removed"`
		Reverted []string `json:"reverted"`
	}
	decode(t, rec, &body)
	if !body.Removed || len(body.Reverted) != 3 {
		t.Errorf("remove = %+v, want all three rows reverted", body)
	}
	if row, _ := store.Get(ctx, "a-1"); row.AgentID != "" {
		t.Error("the row survived the remove")
	}
}

// TestSetupStandaloneSaysSo is the no-hub state: the routes are mounted, and every
// one of them answers that the hub is not configured rather than pretending there is
// nothing to wire.
func TestSetupStandaloneSaysSo(t *testing.T) {
	h, _ := newSetupAPI(t, nil)

	rec := setupPost(t, h, "/api/setup/plan", `{"agentIds":["a-1"]}`, callerToken, adminContext)
	wantError(t, rec, http.StatusServiceUnavailable, "hub not configured")
}

func setupDelete(t *testing.T, h http.Handler, path, credential, caller string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, path, nil)
	if credential != "" {
		req.Header.Set(callerHeader, credential)
	}
	if caller != "" {
		req.Header.Set(contextHead, caller)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// wire records an install row for each agent.
func wire(t *testing.T, store *setup.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := store.Save(context.Background(), setup.Install{AgentID: id, GroupID: "g-1", ImageID: "img-1"}); err != nil {
			t.Fatal(err)
		}
	}
}

// The per-agent dreaming routes from #33 are gone: dreaming is one setting now.
func TestRemovedRoutesAnswer404(t *testing.T) {
	h, _ := newSetupAPI(t, setupHub())
	if rec := setupGet(t, h, "/api/setup/dreaming", callerToken, adminContext); rec.Code != http.StatusNotFound {
		t.Errorf("GET /api/setup/dreaming = %d, want 404", rec.Code)
	}
	body := `{"agentIds":["a-1"],"provider":"anthropic","model":"m1","apiKey":"sk-very-secret"}`
	if rec := setupPost(t, h, "/api/setup/dreaming", body, callerToken, adminContext); rec.Code != http.StatusNotFound {
		t.Errorf("POST /api/setup/dreaming = %d, want 404", rec.Code)
	}
	if rec := setupDelete(t, h, "/api/setup/dreaming/a-1", callerToken, adminContext); rec.Code != http.StatusNotFound {
		t.Errorf("DELETE /api/setup/dreaming/a-1 = %d, want 404", rec.Code)
	}
}

// Removing an agent that dreams tears its dreamer down, then takes the wiring back.
func TestSetupRemoveTearsDownDreaming(t *testing.T) {
	fh := setupHub()
	fh.Agents = append(fh.Agents, setup.AgentState{ID: "d-1", GroupID: "g-1", ImageID: "img-1"})
	fh.Triggers = map[string]bool{"cron-1": true}
	h, store, binds := newSetupAPIWithBinds(t, fh)
	wire(t, store, "a-1")
	if err := binds.Bind(context.Background(), dream.Binding{Dreamer: "d-1", Target: "a-1", GroupID: "g-1", ImageID: "img-1", TriggerID: "cron-1"}); err != nil {
		t.Fatal(err)
	}
	rec := setupPost(t, h, "/api/setup/installs/a-1/remove", "", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if len(fh.DeletedAgents) != 1 || len(fh.DeletedTriggers) != 1 {
		t.Fatalf("deleted agents=%v triggers=%v", fh.DeletedAgents, fh.DeletedTriggers)
	}
	if row, _ := store.Get(context.Background(), "a-1"); row.AgentID != "" {
		t.Fatal("the row stayed")
	}
}

func newSettingsAPI(t *testing.T, h setup.Hub, kick chan<- struct{}) http.Handler {
	t.Helper()
	handler, _, _ := newSettingsFixture(t, h, kick)
	return handler
}

// newSettingsFixture is newSettingsAPI with the install table and the settings store
// in hand, for tests that seed or read them directly.
func newSettingsFixture(t *testing.T, h setup.Hub, kick chan<- struct{}) (http.Handler, *setup.Store, *settings.Store) {
	t.Helper()
	store, err := setup.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	binds, err := dream.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("dream.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = binds.Close() })
	ms, err := settings.OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("settings.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = ms.Close() })
	return NewSetup(h, store, binds, ms, nil, kick), store, ms
}

func setupPut(t *testing.T, h http.Handler, path, body, caller string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set(callerHeader, callerToken)
	req.Header.Set(contextHead, caller)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSettingsRoutesAreAdminOnly(t *testing.T) {
	h := newSettingsAPI(t, setupHub(), nil)
	for _, caller := range []string{plainContext, contextFor(hub.Caller{Kind: "agent", IsAdmin: true})} {
		for _, path := range []string{"/api/setup/settings", "/api/setup/eligibility"} {
			if rec := setupGet(t, h, path, callerToken, caller); rec.Code != http.StatusForbidden {
				t.Errorf("GET %s = %d, want 403", path, rec.Code)
			}
		}
		if rec := setupPut(t, h, "/api/setup/settings", `{"memoryAll":true}`, caller); rec.Code != http.StatusForbidden {
			t.Errorf("PUT settings = %d, want 403", rec.Code)
		}
	}
}

func decodeSettings(t *testing.T, rec *httptest.ResponseRecorder) settingsView {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var v settingsView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return v
}

func TestSettingsPutPartialUpdate(t *testing.T) {
	h := newSettingsAPI(t, setupHub(), nil)
	setupPut(t, h, "/api/setup/settings", `{"excluded":["a-1"]}`, adminContext)
	v := decodeSettings(t, setupPut(t, h, "/api/setup/settings", `{"memoryAll":true}`, adminContext))
	if !v.MemoryAll || len(v.Excluded) != 1 || v.Excluded[0] != (excludedView{"a-1", "Alpha"}) {
		t.Errorf("got %+v, want memoryAll with a-1/Alpha kept", v)
	}
	if v.UpdatedBy != "u-admin" {
		t.Errorf("updatedBy = %q, want u-admin", v.UpdatedBy)
	}
	// And the other way: excluded replaced, memoryAll kept.
	v = decodeSettings(t, setupPut(t, h, "/api/setup/settings", `{"excluded":[]}`, adminContext))
	if !v.MemoryAll || len(v.Excluded) != 0 {
		t.Errorf("got %+v, want memoryAll kept and no exclusions", v)
	}
}

func TestSettingsPutKeepsUnknownExcludedIDs(t *testing.T) {
	h := newSettingsAPI(t, setupHub(), nil)
	setupPut(t, h, "/api/setup/settings", `{"excluded":["a-nope"]}`, adminContext)
	v := decodeSettings(t, setupGet(t, h, "/api/setup/settings", callerToken, adminContext))
	if len(v.Excluded) != 1 || v.Excluded[0] != (excludedView{"a-nope", "unknown"}) {
		t.Errorf("excluded = %+v, want a-nope/unknown", v.Excluded)
	}
}

func TestTurningMemoryAllOnKicksTheLoop(t *testing.T) {
	kick := make(chan struct{}, 1)
	h := newSettingsAPI(t, setupHub(), kick)
	setupPut(t, h, "/api/setup/settings", `{"memoryAll":true}`, adminContext)
	if len(kick) != 1 {
		t.Fatalf("kicks after false->true = %d, want 1", len(kick))
	}
	<-kick
	setupPut(t, h, "/api/setup/settings", `{"memoryAll":true}`, adminContext)
	if len(kick) != 0 {
		t.Errorf("kicks after true->true = %d, want 0", len(kick))
	}
	// A full channel must not block the request.
	setupPut(t, h, "/api/setup/settings", `{"memoryAll":false}`, adminContext)
	kick <- struct{}{}
	setupPut(t, h, "/api/setup/settings", `{"memoryAll":true}`, adminContext)
}

func TestEligibilityUsesTheAdminCredential(t *testing.T) {
	fh := setupHub()
	fh.Agents = append(fh.Agents, setup.AgentState{ID: "a-2", Name: "Beta", ImageID: "img-1", GroupID: "g-other"})
	h := newSettingsAPI(t, fh, nil)
	rec := setupGet(t, h, "/api/setup/eligibility", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got struct {
		Ineligible      []setup.Ineligible `json:"ineligible"`
		EligibleUnwired int                `json:"eligibleUnwired"`
		Wired           int                `json:"wired"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Ineligible) != 1 || got.Ineligible[0].AgentID != "a-2" || got.Ineligible[0].Reason != setup.ReasonNoGroupAccess {
		t.Errorf("ineligible = %+v, want a-2 with %q", got.Ineligible, setup.ReasonNoGroupAccess)
	}
	if got.EligibleUnwired != 1 || got.Wired != 0 {
		t.Errorf("unwired/wired = %d/%d, want 1/0", got.EligibleUnwired, got.Wired)
	}
	if len(fh.ListCreds) != 1 || fh.ListCreds[0] != callerToken {
		t.Errorf("listing credentials = %v, want [%s]", fh.ListCreds, callerToken)
	}
}

func excludedIDs(v settingsView) []string {
	ids := []string{}
	for _, e := range v.Excluded {
		ids = append(ids, e.AgentID)
	}
	return ids
}

func TestSettingsPutDeltasApplyToStoredList(t *testing.T) {
	h := newSettingsAPI(t, setupHub(), nil)
	setupPut(t, h, "/api/setup/settings", `{"excluded":["a","b"]}`, adminContext)
	v := decodeSettings(t, setupPut(t, h, "/api/setup/settings", `{"excludeAdd":["c"]}`, adminContext))
	if got := excludedIDs(v); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("after add: %v, want [a b c]", got)
	}
	v = decodeSettings(t, setupPut(t, h, "/api/setup/settings", `{"excludeRemove":["a"]}`, adminContext))
	if got := excludedIDs(v); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("after remove: %v, want [b c]", got)
	}
	// Adding an id already there keeps one of it.
	v = decodeSettings(t, setupPut(t, h, "/api/setup/settings", `{"excludeAdd":["b"]}`, adminContext))
	if got := excludedIDs(v); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("after re-add: %v, want [b c]", got)
	}
}

func TestSettingsPutBodyTooLarge(t *testing.T) {
	h := newSettingsAPI(t, setupHub(), nil)
	body := `{"excludeAdd":["` + strings.Repeat("x", 70<<10) + `"]}`
	rec := setupPut(t, h, "/api/setup/settings", body, adminContext)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body)
	}
	v := decodeSettings(t, setupGet(t, h, "/api/setup/settings", callerToken, adminContext))
	if len(v.Excluded) != 0 {
		t.Errorf("excluded = %+v, want nothing stored", v.Excluded)
	}
}

func TestChangingExclusionsKicksTheLoop(t *testing.T) {
	kick := make(chan struct{}, 1)
	h := newSettingsAPI(t, setupHub(), kick)
	setupPut(t, h, "/api/setup/settings", `{"excludeAdd":["a-1"]}`, adminContext)
	if len(kick) != 1 {
		t.Fatalf("kicks after an exclusion = %d, want 1", len(kick))
	}
	<-kick
	setupPut(t, h, "/api/setup/settings", `{"excludeAdd":["a-1"]}`, adminContext)
	if len(kick) != 0 {
		t.Errorf("kicks after a no-op add = %d, want 0", len(kick))
	}
	setupPut(t, h, "/api/setup/settings", `{"excludeRemove":["a-1"]}`, adminContext)
	if len(kick) != 1 {
		t.Errorf("kicks after an include-again = %d, want 1", len(kick))
	}
}

func TestRemoveWhileMemoryAllOnAlsoExcludes(t *testing.T) {
	fh := setupHub()
	h, store, ms := newSettingsFixture(t, fh, nil)
	ctx := t.Context()
	removeOnce := func() (bool, []string) {
		t.Helper()
		if _, _, err := setup.Apply(ctx, fh, store, callerToken, setup.Input{AgentIDs: []string{"a-1"}}, []string{"g-1"}, false); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		rec := setupPost(t, h, "/api/setup/installs/a-1/remove", "", callerToken, adminContext)
		if rec.Code != http.StatusOK {
			t.Fatalf("remove = %d %s", rec.Code, rec.Body)
		}
		var body struct {
			Removed  bool `json:"removed"`
			Excluded bool `json:"excluded"`
		}
		decode(t, rec, &body)
		v, err := ms.Get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return body.Excluded, v.Excluded
	}

	// Off: a plain remove, nothing excluded.
	if said, stored := removeOnce(); said || len(stored) != 0 {
		t.Fatalf("memoryAll off: excluded=%v stored=%v, want neither", said, stored)
	}
	// On: the remove also excludes, and says so.
	if _, err := ms.Update(ctx, "t", func(s *settings.Settings) { s.MemoryAll = true }); err != nil {
		t.Fatal(err)
	}
	if said, stored := removeOnce(); !said || !slices.Equal(stored, []string{"a-1"}) {
		t.Fatalf("memoryAll on: excluded=%v stored=%v, want true and [a-1]", said, stored)
	}
}

// imageErrHub fails GetImage with a server error for the images it names.
type imageErrHub struct {
	*setup.FakeHub
	broken map[string]bool
	reads  []string
}

func (h *imageErrHub) GetImage(ctx context.Context, cred, id string) (setup.ImageState, error) {
	h.reads = append(h.reads, id)
	if h.broken[id] {
		return setup.ImageState{}, setup.ServerErr()
	}
	return h.FakeHub.GetImage(ctx, cred, id)
}

type eligibilityBody struct {
	Ineligible      []setup.Ineligible `json:"ineligible"`
	EligibleUnwired int                `json:"eligibleUnwired"`
	Wired           int                `json:"wired"`
}

func TestEligibilitySkipsAnUnreadableImage(t *testing.T) {
	fh := setupHub()
	fh.Agents = append(fh.Agents, setup.AgentState{ID: "a-2", Name: "Beta", ImageID: "img-broken", GroupID: "g-1"})
	hh := &imageErrHub{FakeHub: fh, broken: map[string]bool{"img-broken": true}}
	h := newSettingsAPI(t, hh, nil)
	rec := setupGet(t, h, "/api/setup/eligibility", callerToken, adminContext)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got eligibilityBody
	decode(t, rec, &got)
	if len(got.Ineligible) != 0 || got.EligibleUnwired != 2 {
		t.Errorf("got %+v, want both agents eligible (an unreadable image is not managed)", got)
	}
}

func TestEligibilityReadsNoImageForAnAgentRuledOutAlready(t *testing.T) {
	fh := setupHub()
	fh.Images["img-x"] = setup.ImageState{ID: "img-x"}
	fh.Images["img-m"] = setup.ImageState{ID: "img-m"}
	fh.Agents = append(fh.Agents,
		setup.AgentState{ID: "a-excl", Name: "Excl", ImageID: "img-x", GroupID: "g-1"},
		setup.AgentState{ID: "a-mgd", Name: "Mgd", ImageID: "img-m", GroupID: "g-1", ManagedBy: "plugin-forgejo"},
	)
	hh := &imageErrHub{FakeHub: fh}
	h, _, ms := newSettingsFixture(t, hh, nil)
	if _, err := ms.Update(t.Context(), "t", func(s *settings.Settings) { s.Excluded = []string{"a-excl"} }); err != nil {
		t.Fatal(err)
	}
	rec := setupGet(t, h, "/api/setup/eligibility", callerToken, adminContext)
	var got eligibilityBody
	decode(t, rec, &got)
	if len(got.Ineligible) != 2 || got.EligibleUnwired != 1 {
		t.Errorf("got %+v, want a-excl and a-mgd ineligible, a-1 eligible", got)
	}
	if !slices.Equal(hh.reads, []string{"img-1"}) {
		t.Errorf("image reads = %v, want only img-1", hh.reads)
	}
}
