package setup

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// FakeHub is a Hub a test drives: agents and images seeded, every write applied to the
// seeded state and written down. The writes are the point — a test of "the plan writes
// nothing" is a test that the log stayed empty, and a test of a full-list PUT is a test
// of exactly which list arrived, while a test of a skill grant is a test of exactly which
// agent id was named.
type FakeHub struct {
	mu sync.Mutex

	Agents []AgentState
	// Images is keyed by image id. A missing image is a 404: GetImage refuses and
	// the plan blocks the agent, which is the state a deleted image really is.
	Images map[string]ImageState
	Groups []string
	// Cred is what BackgroundCredential hands back; any non-empty string will do.
	Cred string

	// SkillMissing, when set, makes SkillExists answer "the hub has no such skill
	// row" — the state of an instance whose plugin sync has not registered it yet.
	SkillMissing bool
	// SkillExistsErr, when set, makes SkillExists fail rather than answer "no" —
	// the state of an instance whose admin has not approved the plugin's skills:read.
	SkillExistsErr error
	// AssignErr and UnassignErr, when set, fail the assignment writes — a 403 from a
	// hub that will not let the plugin write the agent is the case they stand in for.
	AssignErr   error
	UnassignErr error
	// SetToolsErr, when set, fails SetAgentTools; GetToolsErr fails GetAgentTools.
	SetToolsErr error
	GetToolsErr error
	// ToolWrites records every SetAgentTools call as the agent id and the list it sent.
	ToolWrites []ToolWrite

	// RefreshTools, when set, is what RefreshImageTools answers with instead of the
	// image's current catalog — the way a test shows a catalog the image read did
	// not have, which is what a refresh is for.
	RefreshTools    []ImageTool
	RefreshWarnings []string
	RefreshErr      error

	// Writes records every mutation, in order: "update <image>", "tools <image>".
	Writes []string
	// UpdateBodies records the lists each update carried, so a test can pin the
	// full-list rule: the body is the read list plus the addition, never a shorter
	// guess.
	UpdateBodies []UpdateBody
	// Assignments and Unassignments record every skill write as
	// "<skill id> <agent id>", so a test can pin that a grant named the agent's
	// resource id and no other agent's.
	Assignments   []string
	Unassignments []string
	// WriteCreds records the credential of each UpdateImage and AssignSkill call, as
	// "<write> <credential>" with the write spelled as in Writes.
	WriteCreds []string
	// CreatedAgents and CreatedTriggers record the dreamer writes. The agent copy has
	// its APIKey blanked: a fake must not be a place the key outlives the call.
	CreatedAgents   []DreamerAgent
	CreatedTriggers []CronTrigger
	// Triggers holds the live trigger ids; Deleted* record deletions in order.
	Triggers        map[string]bool
	DeletedAgents   []string
	DeletedTriggers []string
	// CreateAgentErr and CreateTriggerErr fail those creates specifically.
	CreateAgentErr   error
	CreateTriggerErr error
	// TriggerExistsErr fails CronTriggerExists alone.
	TriggerExistsErr error
	// HiddenFromList names agents that exist on the hub but that ListAgents omits — a
	// narrowed view or a truncated walk. AgentExistsErr fails AgentExists alone.
	HiddenFromList map[string]bool
	AgentExistsErr error
	// DeletedAgentsFail makes DeleteAgent fail with a server error — a teardown that stalls.
	DeletedAgentsFail bool
	// AgentListIncomplete and TriggerListIncomplete make ListAgentsComplete and
	// ListCronTriggers report a walk that stopped short; TriggerListErr fails the latter.
	AgentListIncomplete bool
	// ListCreds records the credential of each ListAgentsComplete call.
	ListCreds             []string
	TriggerListIncomplete bool
	TriggerListErr        error

	// goneAgents and goneTriggers are resources deleted through the hub's API — by the
	// plugin or in the console (ConsoleDeleteAgent, ConsoleDeleteTrigger). The real hub
	// deletes the ownership row with the resource, and its authz runs before the
	// handler looks the id up, so every later GET or DELETE by the plugin on such an id
	// answers 403, never 404. The fake answers the same way; listings omit them.
	goneAgents   map[string]bool
	goneTriggers map[string]bool
	// TriggerUpdates and LLMUpdates record UpdateCronTrigger and UpdateDreamerLLM calls
	// in order; the LLM copy has its APIKey blanked. UpdateTriggerErr and UpdateLLMErr
	// fail those calls.
	TriggerUpdates   []TriggerUpdateCall
	LLMUpdates       []LLMUpdateCall
	UpdateTriggerErr error
	UpdateLLMErr     error
	// UpdateTriggerFailNext fails that many UpdateCronTrigger calls with a server error,
	// then lets them through; a failed call is not recorded and changes nothing.
	UpdateTriggerFailNext int
	// UpdateTriggerLandThenFailNext applies and records that many UpdateCronTrigger
	// calls but answers each with a server error — a 5xx after commit, or a timeout on
	// a write that landed.
	UpdateTriggerLandThenFailNext int
	// ForbiddenTriggers answers 403 to every update of these triggers: the plugin lost
	// the group they are filed in.
	ForbiddenTriggers map[string]bool
	// PluginGroupsErr fails PluginGroups alone.
	PluginGroupsErr error
	// TriggerEnabled and TriggerSchedules are each live trigger's enabled flag and
	// schedule as the hub holds them: CreateCronTrigger sets them, UpdateCronTrigger
	// applies the fields it carries. Read them through TriggerState.
	TriggerEnabled   map[string]bool
	TriggerSchedules map[string]string
	// UpdateLLMFailNext fails that many UpdateDreamerLLM calls, then lets them through;
	// LLMUpdateAttempts counts every call, failed ones included.
	UpdateLLMFailNext int
	LLMUpdateAttempts int
	// AgentLLMs is each agent's model as GetAgentLLM answers it; CreateAgent and
	// UpdateDreamerLLM keep it current. An agent without an entry is a 404.
	// GetAgentLLMErr fails GetAgentLLM.
	AgentLLMs      map[string]AgentLLM
	GetAgentLLMErr error
	// InvocationsByAgent scripts ListInvocations per agent id; ListInvocationsErr fails it.
	// InvocationQueries records each call's agent and since.
	InvocationsByAgent map[string][]Invocation
	ListInvocationsErr error
	InvocationQueries  []InvocationQuery
	// Err, when set, fails every call — the hub that is down.
	Err error
}

// UpdateBody is one UpdateImage call as recorded: which image, and whether the MCP list
// was carried (non-nil) and with what contents. Skills are not here because they are not
// on the image's write path any more — a field for them would not compile.
type UpdateBody struct {
	ImageID    string
	MCPServers []string
	CarriesMCP bool
}

// ToolWrite is one SetAgentTools call as recorded.
type ToolWrite struct {
	AgentID      string
	EnabledTools []string
}

// TriggerUpdateCall is one UpdateCronTrigger call as recorded.
type TriggerUpdateCall struct {
	TriggerID string
	Update    CronTriggerUpdate
}

// LLMUpdateCall is one UpdateDreamerLLM call as recorded, key blanked; KeySent says
// whether the call carried one.
type LLMUpdateCall struct {
	AgentID string
	Req     DreamerAgent
	KeySent bool
}

// InvocationQuery is one ListInvocations call as recorded.
type InvocationQuery struct {
	AgentID string
	Since   time.Time
}

var _ Hub = (*FakeHub)(nil)

func (f *FakeHub) ListAgents(ctx context.Context, credential string) ([]AgentState, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	var out []AgentState
	for _, a := range f.Agents {
		if !f.HiddenFromList[a.ID] {
			out = append(out, a)
		}
	}
	return out, nil
}

// ListAgentsComplete is ListAgents plus the completeness the test set.
func (f *FakeHub) ListAgentsComplete(ctx context.Context, credential string) ([]AgentState, bool, error) {
	f.mu.Lock()
	f.ListCreds = append(f.ListCreds, credential)
	f.mu.Unlock()
	out, err := f.ListAgents(ctx, credential)
	if err != nil {
		return nil, false, err
	}
	return out, !f.AgentListIncomplete, nil
}

// ListCronTriggers lists the live trigger ids, sorted, so a test reads a stable answer.
func (f *FakeHub) ListCronTriggers(ctx context.Context, credential string) ([]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, false, f.Err
	}
	if f.TriggerListErr != nil {
		return nil, false, f.TriggerListErr
	}
	ids := make([]string, 0, len(f.Triggers))
	for id, live := range f.Triggers {
		if live {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, !f.TriggerListIncomplete, nil
}

// ConsoleDeleteAgent is a human deleting the agent in the console: the agent and its
// ownership row go, so the plugin's later reads and deletes of it answer 403.
func (f *FakeHub) ConsoleDeleteAgent(agentID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeAgent(agentID)
}

// ConsoleDeleteTrigger is the same for a cron trigger.
func (f *FakeHub) ConsoleDeleteTrigger(triggerID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeTrigger(triggerID)
}

func (f *FakeHub) removeAgent(agentID string) {
	kept := f.Agents[:0:0]
	for _, a := range f.Agents {
		if a.ID != agentID {
			kept = append(kept, a)
		}
	}
	f.Agents = kept
	if f.goneAgents == nil {
		f.goneAgents = map[string]bool{}
	}
	f.goneAgents[agentID] = true
}

func (f *FakeHub) removeTrigger(triggerID string) {
	delete(f.Triggers, triggerID)
	if f.goneTriggers == nil {
		f.goneTriggers = map[string]bool{}
	}
	f.goneTriggers[triggerID] = true
}

func (f *FakeHub) AgentExists(ctx context.Context, credential, agentID string) (bool, error) {
	if f.Err != nil {
		return false, f.Err
	}
	if f.AgentExistsErr != nil {
		return false, f.AgentExistsErr
	}
	if f.goneAgents[agentID] {
		return false, ForbiddenErr()
	}
	for _, a := range f.Agents {
		if a.ID == agentID {
			return true, nil
		}
	}
	return false, nil
}

func (f *FakeHub) GetImage(ctx context.Context, credential, imageID string) (ImageState, error) {
	if f.Err != nil {
		return ImageState{}, f.Err
	}
	img, ok := f.Images[imageID]
	if !ok {
		return ImageState{}, &notFoundError{imageID}
	}
	return copyImage(img), nil
}

// notFoundError stands in for the hub's 404 so tests need no HTTP server to say "that
// resource is gone". It is not image-specific: a test hands it to UnassignErr to say the
// agent a remove addressed has been deleted.
type notFoundError struct{ id string }

func (e *notFoundError) Error() string  { return fmt.Sprintf("setup: no such resource %s", e.id) }
func (e *notFoundError) NotFound() bool { return true }

// GoneErr is that 404 for a test that wants to say "the hub does not have this" without
// naming the fake's internals.
func GoneErr(id string) error { return &notFoundError{id} }

// statusErr stands in for a hub that refuses a call by status — the 403 of an agent the
// plugin may not write — so a test can assert how a refusal surfaces.
type statusErr struct{ code int }

func (e *statusErr) Error() string { return fmt.Sprintf("hub returned %d", e.code) }

// StatusCode is the status the fake answered with, read the way a real
// *hub.StatusError's Code is.
func (e *statusErr) StatusCode() int { return e.code }

// Refusal is the hub's own answer for the two statuses that are refusals, so the
// fake is read the same way a real *hub.StatusError is.
func (e *statusErr) Refusal() (int, bool) {
	if e.code == 401 || e.code == 403 {
		return e.code, true
	}
	return 0, false
}

// ForbiddenErr is the 403 a hub answers when the plugin's permissions do not cover the
// agent write an assignment is.
func ForbiddenErr() error { return &statusErr{403} }

// ServerErr is the 500 a hub answers when it is broken: a failure to report, not a
// statement about the wiring, and the installs row must not be rewritten for it.
func ServerErr() error { return &statusErr{500} }

// BadRequestErr is the 400 a hub answers when it rejects a write as invalid.
func BadRequestErr() error { return &statusErr{400} }

func (f *FakeHub) UpdateImage(ctx context.Context, credential, imageID string, mcpServers *[]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	img, ok := f.Images[imageID]
	if !ok {
		return &notFoundError{imageID}
	}
	body := UpdateBody{ImageID: imageID}
	if mcpServers != nil {
		img.MCPServers = append([]string{}, *mcpServers...)
		body.MCPServers, body.CarriesMCP = *mcpServers, true
	}
	f.Images[imageID] = img
	f.Writes = append(f.Writes, "update "+imageID)
	f.WriteCreds = append(f.WriteCreds, "update "+imageID+" "+credential)
	f.UpdateBodies = append(f.UpdateBodies, body)
	return nil
}

func (f *FakeHub) AssignSkill(ctx context.Context, credential, skillID, agentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.AssignErr != nil {
		return f.AssignErr
	}
	f.Assignments = append(f.Assignments, skillID+" "+agentID)
	f.Writes = append(f.Writes, "assign "+skillID+" "+agentID)
	f.WriteCreds = append(f.WriteCreds, "assign "+skillID+" "+agentID+" "+credential)
	// The grant lands on the agent, so the agent as later read carries it — the way
	// the hub's own list would answer after the write.
	for i, a := range f.Agents {
		if a.ID == agentID && !Contains(a.Skills, skillID) {
			f.Agents[i].Skills = append(append([]string{}, a.Skills...), skillID)
		}
	}
	return nil
}

func (f *FakeHub) GetAgentTools(ctx context.Context, credential, agentID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if f.GetToolsErr != nil {
		return nil, f.GetToolsErr
	}
	if f.goneAgents[agentID] {
		return nil, ForbiddenErr()
	}
	for _, a := range f.Agents {
		if a.ID == agentID {
			return append([]string{}, a.EnabledTools...), nil
		}
	}
	return nil, &notFoundError{agentID}
}

func (f *FakeHub) SetAgentTools(ctx context.Context, credential, agentID string, enabledTools []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.SetToolsErr != nil {
		return f.SetToolsErr
	}
	if f.goneAgents[agentID] {
		return ForbiddenErr()
	}
	for i, a := range f.Agents {
		if a.ID == agentID {
			sent := append([]string{}, enabledTools...)
			f.Agents[i].EnabledTools = sent
			f.ToolWrites = append(f.ToolWrites, ToolWrite{AgentID: agentID, EnabledTools: sent})
			f.Writes = append(f.Writes, "grant "+agentID)
			f.WriteCreds = append(f.WriteCreds, "grant "+agentID+" "+credential)
			return nil
		}
	}
	return &notFoundError{agentID}
}

func (f *FakeHub) UnassignSkill(ctx context.Context, credential, skillID, agentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.UnassignErr != nil {
		return f.UnassignErr
	}
	f.Unassignments = append(f.Unassignments, skillID+" "+agentID)
	f.Writes = append(f.Writes, "unassign "+skillID+" "+agentID)
	for i, a := range f.Agents {
		if a.ID == agentID {
			f.Agents[i].Skills = Without(a.Skills, skillID)
		}
	}
	return nil
}

func (f *FakeHub) SkillExists(ctx context.Context, credential, skillID string) (bool, error) {
	if f.Err != nil {
		return false, f.Err
	}
	if f.SkillExistsErr != nil {
		return false, f.SkillExistsErr
	}
	return !f.SkillMissing, nil
}

func (f *FakeHub) RefreshImageTools(ctx context.Context, credential, imageID string) ([]ImageTool, []string, error) {
	if f.Err != nil {
		return nil, nil, f.Err
	}
	if f.RefreshErr != nil {
		return nil, nil, f.RefreshErr
	}
	if f.RefreshTools != nil {
		return append([]ImageTool{}, f.RefreshTools...), append([]string{}, f.RefreshWarnings...), nil
	}
	img, ok := f.Images[imageID]
	if !ok {
		return nil, nil, &notFoundError{imageID}
	}
	return append([]ImageTool{}, img.Tools...), nil, nil
}

func (f *FakeHub) SetImageTools(ctx context.Context, credential, imageID string, tools []ImageTool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	img, ok := f.Images[imageID]
	if !ok {
		return &notFoundError{imageID}
	}
	img.Tools = append([]ImageTool{}, tools...)
	f.Images[imageID] = img
	f.Writes = append(f.Writes, "tools "+imageID)
	return nil
}

func (f *FakeHub) PluginGroups(ctx context.Context) ([]string, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	if f.PluginGroupsErr != nil {
		return nil, f.PluginGroupsErr
	}
	return append([]string{}, f.Groups...), nil
}

func (f *FakeHub) BackgroundCredential(ctx context.Context) (string, error) {
	if f.Err != nil {
		return "", f.Err
	}
	if f.Cred == "" {
		return "bg", nil
	}
	return f.Cred, nil
}

func copyImage(img ImageState) ImageState {
	out := img
	out.MCPServers = append([]string{}, img.MCPServers...)
	out.Tools = append([]ImageTool{}, img.Tools...)
	return out
}

func (f *FakeHub) CreateAgent(ctx context.Context, credential string, req DreamerAgent) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if f.CreateAgentErr != nil {
		return "", f.CreateAgentErr
	}
	if err := ValidateProvider(req.Provider, req.CustomURL); err != nil {
		return "", err
	}
	req.APIKey = ""
	f.CreatedAgents = append(f.CreatedAgents, req)
	id := fmt.Sprintf("agent-%d", len(f.CreatedAgents))
	f.setLLM(id, req)
	// The new agent is on the hub now, and lists like any other.
	f.Agents = append(f.Agents, AgentState{
		ID: id, Name: req.DisplayName, GroupID: req.GroupID, ImageID: req.ImageID,
		Skills: append([]string{}, req.Skills...), ManagedBy: ManagedBy,
	})
	f.Writes = append(f.Writes, "create-agent "+id)
	return id, nil
}

func (f *FakeHub) DeleteAgent(ctx context.Context, credential, agentID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.DeletedAgentsFail {
		return ServerErr()
	}
	if f.goneAgents[agentID] {
		return ForbiddenErr()
	}
	// An id the hub never had is the real hub's swallowed 404: recorded, no error.
	f.removeAgent(agentID)
	f.DeletedAgents = append(f.DeletedAgents, agentID)
	f.Writes = append(f.Writes, "delete-agent "+agentID)
	return nil
}

func (f *FakeHub) CreateCronTrigger(ctx context.Context, credential string, req CronTrigger) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return "", f.Err
	}
	if f.CreateTriggerErr != nil {
		return "", f.CreateTriggerErr
	}
	f.CreatedTriggers = append(f.CreatedTriggers, req)
	id := fmt.Sprintf("cron-%d", len(f.CreatedTriggers))
	if f.Triggers == nil {
		f.Triggers = map[string]bool{}
	}
	f.Triggers[id] = true
	f.applyTrigger(id, CronTriggerUpdate{Schedule: &req.Schedule, Enabled: &req.Enabled})
	f.Writes = append(f.Writes, "create-trigger "+id)
	return id, nil
}

func (f *FakeHub) DeleteCronTrigger(ctx context.Context, credential, triggerID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.goneTriggers[triggerID] {
		return ForbiddenErr()
	}
	f.removeTrigger(triggerID)
	f.DeletedTriggers = append(f.DeletedTriggers, triggerID)
	f.Writes = append(f.Writes, "delete-trigger "+triggerID)
	return nil
}

func (f *FakeHub) CronTriggerExists(ctx context.Context, credential, triggerID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return false, f.Err
	}
	if f.TriggerExistsErr != nil {
		return false, f.TriggerExistsErr
	}
	if f.goneTriggers[triggerID] {
		return false, ForbiddenErr()
	}
	return f.Triggers[triggerID], nil
}

func (f *FakeHub) UpdateCronTrigger(ctx context.Context, credential, triggerID string, u CronTriggerUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	if f.UpdateTriggerErr != nil {
		return f.UpdateTriggerErr
	}
	if f.UpdateTriggerFailNext > 0 {
		f.UpdateTriggerFailNext--
		return ServerErr()
	}
	if f.goneTriggers[triggerID] || f.ForbiddenTriggers[triggerID] {
		return ForbiddenErr()
	}
	if !f.Triggers[triggerID] {
		return &notFoundError{triggerID}
	}
	f.TriggerUpdates = append(f.TriggerUpdates, TriggerUpdateCall{TriggerID: triggerID, Update: u})
	f.applyTrigger(triggerID, u)
	f.Writes = append(f.Writes, "update-trigger "+triggerID)
	if f.UpdateTriggerLandThenFailNext > 0 {
		f.UpdateTriggerLandThenFailNext--
		return ServerErr()
	}
	return nil
}

// applyTrigger writes the fields u carries onto the trigger's held state.
func (f *FakeHub) applyTrigger(triggerID string, u CronTriggerUpdate) {
	if f.TriggerEnabled == nil {
		f.TriggerEnabled = map[string]bool{}
	}
	if f.TriggerSchedules == nil {
		f.TriggerSchedules = map[string]string{}
	}
	if u.Enabled != nil {
		f.TriggerEnabled[triggerID] = *u.Enabled
	}
	if u.Schedule != nil {
		f.TriggerSchedules[triggerID] = *u.Schedule
	}
}

// TriggerState is the trigger's enabled flag and schedule as the hub holds them.
func (f *FakeHub) TriggerState(triggerID string) (enabled bool, schedule string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.TriggerEnabled[triggerID], f.TriggerSchedules[triggerID]
}

func (f *FakeHub) UpdateDreamerLLM(ctx context.Context, credential, agentID string, req DreamerAgent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	f.LLMUpdateAttempts++
	if f.UpdateLLMErr != nil {
		return f.UpdateLLMErr
	}
	if f.UpdateLLMFailNext > 0 {
		f.UpdateLLMFailNext--
		return ServerErr()
	}
	if err := ValidateProvider(req.Provider, req.CustomURL); err != nil {
		return err
	}
	if f.goneAgents[agentID] {
		return ForbiddenErr()
	}
	sent := req.APIKey != ""
	req.APIKey = ""
	f.LLMUpdates = append(f.LLMUpdates, LLMUpdateCall{AgentID: agentID, Req: req, KeySent: sent})
	f.setLLM(agentID, req)
	f.Writes = append(f.Writes, "update-llm "+agentID)
	return nil
}

func (f *FakeHub) ListInvocations(ctx context.Context, credential, agentID string, since time.Time) ([]Invocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if f.ListInvocationsErr != nil {
		return nil, f.ListInvocationsErr
	}
	f.InvocationQueries = append(f.InvocationQueries, InvocationQuery{AgentID: agentID, Since: since})
	var out []Invocation
	for _, i := range f.InvocationsByAgent[agentID] {
		if !i.StartTime.Before(since) {
			out = append(out, i)
		}
	}
	return out, nil
}

func (f *FakeHub) setLLM(agentID string, req DreamerAgent) {
	if f.AgentLLMs == nil {
		f.AgentLLMs = map[string]AgentLLM{}
	}
	f.AgentLLMs[agentID] = AgentLLM{Provider: req.Provider, Model: req.Model, CustomURL: req.CustomURL}
}

func (f *FakeHub) GetAgentLLM(ctx context.Context, credential, agentID string) (AgentLLM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return AgentLLM{}, f.Err
	}
	if f.GetAgentLLMErr != nil {
		return AgentLLM{}, f.GetAgentLLMErr
	}
	if f.goneAgents[agentID] {
		return AgentLLM{}, ForbiddenErr()
	}
	llm, ok := f.AgentLLMs[agentID]
	if !ok {
		return AgentLLM{}, &notFoundError{agentID}
	}
	return llm, nil
}
