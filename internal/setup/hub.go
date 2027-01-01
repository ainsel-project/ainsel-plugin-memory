package setup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"time"

	hubpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	providerpkg "github.com/ainsel-project/ainsel-plugin-memory/internal/provider"
)

// Hub is the platform as setup sees it: the agent list to pick from — each agent with
// the skills it carries — the image to read and write, the skill assignments that grant
// this plugin's skill to an agent, the MCP refresh that fills a catalog, and the
// plugin's own group access. Every method takes the credential to ask with explicitly,
// because which identity a call rides on is the question this package has to keep
// answering: a wizard request runs as the caller who clicked, the re-apply loop runs as
// the plugin, and the two must not be confused.
//
// Two route keys are worth naming, because both are easy to get wrong from the hub's
// own route spellings. An agent's address is its resource **id** — AgentState.ID, the
// value the hub's referrer objects call agentId — and never its display name, which is
// what AgentState.Name holds. And a skill is addressed by its id, which for a plugin's
// own skill is "<pluginID>-<skillName>": for this plugin that is SkillName itself.
type Hub interface {
	// ListAgents returns every agent the credential's identity may read, with the
	// image each runs on, the group each is filed under, and the skill ids each
	// carries — the read that tells setup whether its skill is already granted.
	//
	// The skills of that read are the load-bearing field, and it has to be a plain
	// array of skill id strings — the shape the hub's skills-shape migration left
	// agents on the wire with. It is worth naming because the same payload carries
	// `imageRef` as an object: a `skills` that arrives as referrer objects, or that the
	// list endpoint omits while only the detail route fills it, decodes to an empty
	// list here, and then "the agent does not hold the skill" is true forever — the
	// wizard re-grants and the loop re-grants, every pass, with nothing to show for it.
	// That is the same silent-forever-retry class this read replaced, one layer up, and
	// this is the first place to look if a wiring never reports itself as settled.
	ListAgents(ctx context.Context, credential string) ([]AgentState, error)

	// ListAgentsComplete is ListAgents that also says whether the walk was complete:
	// false when the hub stopped handing out items short of the total it reported, or
	// the walk hit its page cap. Only a complete listing can prove an absence, and the
	// gone checks (AgentGone) use nothing else.
	ListAgentsComplete(ctx context.Context, credential string) (agents []AgentState, complete bool, err error)

	// ListCronTriggers returns the ids of every cron trigger the credential's identity
	// may read — GET /api/v1/cron-triggers, walked page by page — and whether the walk
	// was complete, on the same terms as ListAgentsComplete. It needs triggers:read.
	ListCronTriggers(ctx context.Context, credential string) (triggerIDs []string, complete bool, err error)

	// GetImage reads one image. A missing image comes back as a *hub.StatusError
	// with code 404 — the caller decides whether that is "the image was deleted" or
	// a failure to report.
	GetImage(ctx context.Context, credential, imageID string) (ImageState, error)

	// UpdateImage writes back a full list, or leaves the field alone when the
	// pointer is nil — the hub's keep-versus-set rule. Callers pass lists they read
	// and changed, never lists invented from expectation. Env is never sent: it is
	// where the image's secrets are, and a write that omits it leaves every secret
	// exactly where it was.
	//
	// Skills are not part of an image. Since the hub moved skill grants onto agents,
	// this write carries the MCP server list and nothing else.
	UpdateImage(ctx context.Context, credential, imageID string, mcpServers *[]string) error

	// AssignSkill grants a skill to one agent: PUT
	// /api/v1/skills/{skillID}/assignments/{agentID}. agentID is the agent's resource
	// id (AgentState.ID) — the route segment is spelled {agentName} and takes the
	// resource name, not AgentState.Name's display name, and passing the display name
	// 404s every write. The hub's own skill id goes in skillID; for this plugin's
	// skill that is SkillName. Assigning a skill the agent already holds succeeds
	// without touching the agent, so no read-before-write is needed here.
	AssignSkill(ctx context.Context, credential, skillID, agentID string) error

	// UnassignSkill takes a skill back from one agent: DELETE
	// /api/v1/skills/{skillID}/assignments/{agentID}. The same route-key rule as
	// AssignSkill, and the same idempotence — an agent that does not hold the skill is
	// not an error. It touches that one agent alone: a co-resident agent that holds the
	// same skill is untouched by this call.
	//
	// Idempotence covers an agent that does not hold the skill, not a resource that is
	// gone: whether the hub answers 204 or 404 for an assignment whose **agent** (or
	// whose skill row) no longer exists is not something this plugin can prove from the
	// fixtures, so Remove treats a 404 here as "already not there" and deletes its
	// install row rather than failing forever on an agent nobody can delete the grant
	// from. A 403 stays an error — that one is a refusal, not an absence.
	UnassignSkill(ctx context.Context, credential, skillID, agentID string) error

	// GetAgentTools reads one agent's tool grant: GET /api/v1/agents/{id}, decoding
	// enabledTools. A missing agent comes back as a *hub.StatusError with code 404.
	GetAgentTools(ctx context.Context, credential, agentID string) ([]string, error)

	// SetAgentTools writes one agent's whole tool grant: PUT /api/v1/agents/{id} with
	// enabledTools and nothing else. The hub replaces the list with the body, so callers
	// pass the list they read with ToolGrant added or taken away — never a list made up
	// from expectation. The hub checks each name against the agent's image catalog and
	// effective MCP servers, which is why the image's MCP row has to land first.
	SetAgentTools(ctx context.Context, credential, agentID string, enabledTools []string) error

	// SkillExists asks whether the hub has the skill row at all: GET
	// /api/v1/skills/{skillID}. A skill the hub does not have cannot be assigned —
	// the assignment would 404 — so the plan asks this before it promises the write.
	// A 404 is the honest "no", not an error. Any other failure (a 403 among them, when
	// the admin has not approved the plugin's skills:read) comes back as an error, and
	// the caller must not read it as a "no".
	SkillExists(ctx context.Context, credential, skillID string) (bool, error)

	// RefreshImageTools makes the hub list each of the image's MCP servers now and
	// returns the catalog that resulted, plus the hub's warnings verbatim. One of
	// those warnings is expected — this plugin's own server cannot be listed
	// anonymously — so the caller filters by name rather than treating any warning
	// as the refresh having failed.
	RefreshImageTools(ctx context.Context, credential, imageID string) (tools []ImageTool, warnings []string, err error)

	// SetImageTools restates the whole catalog with the given enabled flags. The
	// hub replaces the image's tools with what arrives, so callers hand back the
	// catalog as read with only the flags changed — a tool left out of the body is a
	// tool taken off the image.
	SetImageTools(ctx context.Context, credential, imageID string, tools []ImageTool) error

	// PluginGroups returns the group ids the plugin's background identity may act
	// for. It is always read as the plugin, never as a caller.
	PluginGroups(ctx context.Context) ([]string, error)

	// BackgroundCredential mints (and caches) the plugin's own credential, for the
	// loop's calls.
	BackgroundCredential(ctx context.Context) (string, error)

	// CreateAgent creates a dreamer agent: POST /api/v1/agents, stamped
	// managedBy "plugin-memory". Callers pass the plugin's BACKGROUND credential, not
	// the admin's: the hub honours that managedBy stamp only for a plugin credential,
	// and afterwards only the plugin may change or delete the agent. The admin gate is
	// the plugin's own route check, made before this call. The provider key in req
	// travels in this one request and nowhere else. A provider the hub does not know, or
	// "custom" without its URL, is refused here (ValidateProvider), before any call. Returns the agent's
	// resource id.
	CreateAgent(ctx context.Context, credential string, req DreamerAgent) (agentID string, err error)

	// DeleteAgent removes an agent by resource id: DELETE /api/v1/agents/{id}, with the
	// plugin's background credential (see CreateAgent: only the plugin may delete a
	// plugin-managed agent). A 404 is a success. A 403 comes back as an error — it is
	// also what the hub answers for an agent already deleted through its API (the
	// ownership row went with it), so teardown code asks setup's gone rule (gone.go)
	// rather than reading it either way.
	DeleteAgent(ctx context.Context, credential, agentID string) error

	// CreateCronTrigger creates a cron trigger, enabled as req says: POST
	// /api/v1/cron-triggers, with the plugin's background credential like the agent it
	// wakes. Returns the trigger's id.
	CreateCronTrigger(ctx context.Context, credential string, req CronTrigger) (triggerID string, err error)

	// UpdateCronTrigger changes a trigger in place: PUT /api/v1/cron-triggers/{id} with
	// only the fields u sets. The hub patches — an absent field is kept — so no read
	// comes first. It needs triggers:write.
	UpdateCronTrigger(ctx context.Context, credential, triggerID string, u CronTriggerUpdate) error

	// UpdateDreamerLLM changes a dreamer's model: PUT /api/v1/agents/{id} with
	// llm.provider, llm.model and the provider block carrying the key (omitted when
	// req.APIKey is empty). The hub merges llm field by field, so the rest of the LLM
	// block is kept. The key travels in this one request; no error carries a body.
	UpdateDreamerLLM(ctx context.Context, credential, agentID string, req DreamerAgent) error

	// GetAgentLLM reads an agent's model: GET /api/v1/agents/{id}, decoding llm.provider,
	// llm.model and customProvider.url. It needs agents:read. The hub never returns a
	// provider key on this read, and nothing here would decode one.
	GetAgentLLM(ctx context.Context, credential, agentID string) (AgentLLM, error)

	// ListInvocations reads an agent's invocations that started at or after since:
	// GET /api/v1/invocations?agent=<id>&since=<RFC3339>&limit=20. It needs
	// invocations:read.
	ListInvocations(ctx context.Context, credential, agentID string, since time.Time) ([]Invocation, error)

	// DeleteCronTrigger removes a trigger by id with the plugin's background
	// credential; a 404 is a success and a 403 an error, as for agents.
	DeleteCronTrigger(ctx context.Context, credential, triggerID string) error

	// CronTriggerExists is the direct read: GET /api/v1/cron-triggers/{id}. A 404 is
	// "no"; any other failure, a 403 included, is an error. It is one leg of the gone
	// rule, not the whole of it — the hub answers 403 for a trigger deleted through its
	// API — so callers deciding "gone" use TriggerGone (gone.go), which settles a 403
	// against ListCronTriggers.
	CronTriggerExists(ctx context.Context, credential, triggerID string) (bool, error)

	// AgentExists is the direct read: GET /api/v1/agents/{id}. A 404 is "no"; any other
	// failure, a 403 included, is an error. Callers deciding "gone" use AgentGone
	// (gone.go): the hub answers 403 for an agent deleted through its API, and only a
	// 403 plus absence from a complete listing of a plugin group settles that.
	AgentExists(ctx context.Context, credential, agentID string) (bool, error)
}

// HTTPHub is the Hub that talks to a real hub.
type HTTPHub struct {
	client *hubpkg.Client
}

// NewHub builds the setup hub on a hub client. A nil client — a plugin run on its
// own, with no hub — yields no Hub at all, which is how every caller learns to say
// "the hub is not configured" instead of failing a request on an empty address.
func NewHub(c *hubpkg.Client) *HTTPHub {
	if c == nil {
		return nil
	}
	return &HTTPHub{client: c}
}

var _ Hub = (*HTTPHub)(nil)

// agentsPageSize and maxAgentPages mirror the console's reads: the options route has
// to see every agent the caller may read — it filters down to the plugin's groups
// after the walk — and the walk stops rather than spin if a hub never ends its list.
const (
	agentsPageSize = 200
	maxAgentPages  = 50
)

func (h *HTTPHub) ListAgents(ctx context.Context, credential string) ([]AgentState, error) {
	all, _, err := h.ListAgentsComplete(ctx, credential)
	return all, err
}

func (h *HTTPHub) ListAgentsComplete(ctx context.Context, credential string) ([]AgentState, bool, error) {
	var all []AgentState
	seen := 0
	for page := 1; page <= maxAgentPages; page++ {
		query := url.Values{
			"page":     {strconv.Itoa(page)},
			"pageSize": {strconv.Itoa(agentsPageSize)},
		}
		var answer struct {
			Items []struct {
				ID           string   `json:"id"`
				Name         string   `json:"name"`
				GroupID      string   `json:"groupId"`
				Skills       []string `json:"skills"`
				EnabledTools []string `json:"enabledTools"`
				ManagedBy    string   `json:"managedBy"`
				ImageRef     struct {
					Name string `json:"name"`
				} `json:"imageRef"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if err := h.client.GetJSON(ctx, credential, "/api/v1/agents", query, &answer); err != nil {
			return nil, false, fmt.Errorf("setup: cannot list the agents: %w", err)
		}
		seen += len(answer.Items)
		for _, item := range answer.Items {
			if item.ID == "" {
				continue
			}
			all = append(all, AgentState{
				ID: item.ID, Name: item.Name,
				ImageID: item.ImageRef.Name, GroupID: item.GroupID,
				Skills: item.Skills, EnabledTools: item.EnabledTools, ManagedBy: item.ManagedBy,
			})
		}
		if seen >= answer.Total {
			return all, true, nil
		}
		if len(answer.Items) == 0 {
			// The hub stopped handing out items short of the total it reported.
			return all, false, nil
		}
	}
	// The page cap was reached with items still to come.
	return all, false, nil
}

// cronTriggersPageSize is the hub's largest page (pagination.go's maxPageSize); a
// bigger one is clamped, which would make the walk's page arithmetic lie.
const cronTriggersPageSize = 200

func (h *HTTPHub) ListCronTriggers(ctx context.Context, credential string) ([]string, bool, error) {
	var ids []string
	seen := 0
	for page := 1; page <= maxAgentPages; page++ {
		query := url.Values{
			"page":     {strconv.Itoa(page)},
			"pageSize": {strconv.Itoa(cronTriggersPageSize)},
		}
		var answer struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			Total int `json:"total"`
		}
		if err := h.client.GetJSON(ctx, credential, "/api/v1/cron-triggers", query, &answer); err != nil {
			return nil, false, fmt.Errorf("setup: cannot list the cron triggers: %w", err)
		}
		seen += len(answer.Items)
		for _, item := range answer.Items {
			if item.ID != "" {
				ids = append(ids, item.ID)
			}
		}
		if seen >= answer.Total {
			return ids, true, nil
		}
		if len(answer.Items) == 0 {
			return ids, false, nil
		}
	}
	return ids, false, nil
}

func (h *HTTPHub) GetImage(ctx context.Context, credential, imageID string) (ImageState, error) {
	var resp struct {
		ID          string      `json:"id"`
		DisplayName string      `json:"displayName"`
		Tools       []ImageTool `json:"tools"`
		ManagedBy   string      `json:"managedBy"`
		MCPServers  []struct {
			Name string `json:"name"`
		} `json:"mcpServers"`
	}
	path := "/api/v1/agent-images/" + url.PathEscape(imageID)
	if err := h.client.GetJSON(ctx, credential, path, nil, &resp); err != nil {
		return ImageState{}, err
	}
	img := ImageState{
		ID:          resp.ID,
		DisplayName: resp.DisplayName,
		Tools:       resp.Tools,
		ManagedBy:   resp.ManagedBy,
	}
	if img.ID == "" {
		img.ID = imageID
	}
	for _, m := range resp.MCPServers {
		img.MCPServers = append(img.MCPServers, m.Name)
	}
	return img, nil
}

// updateImageRequest is PUT /api/v1/agent-images/{id}'s body. The pointer is the
// hub's own absent-versus-empty distinction, and the absence of everything else —
// imageURL, env, and every skill field — is the point: a field the body does not carry
// is a field the hub keeps, which is how a write next to a secret never has to read the
// secret. Skills are deliberately absent: a skill grant is an agent's, not an image's,
// and a body that still named one would be a body the hub silently ignores.
type updateImageRequest struct {
	MCPServers *[]string `json:"mcpServers,omitempty"`
}

func (h *HTTPHub) UpdateImage(ctx context.Context, credential, imageID string, mcpServers *[]string) error {
	body := updateImageRequest{MCPServers: mcpServers}
	path := "/api/v1/agent-images/" + url.PathEscape(imageID)
	if err := h.client.PutJSON(ctx, credential, path, body, nil); err != nil {
		return fmt.Errorf("setup: cannot update image %s: %w", imageID, err)
	}
	return nil
}

// skillAssignmentPath is the route both assignment verbs address. agentID is the
// agent's resource id — the {agentName} segment takes the resource name, not the
// display name — and skillID is the hub's skill id, SkillName for this plugin's own.
func skillAssignmentPath(skillID, agentID string) string {
	return "/api/v1/skills/" + url.PathEscape(skillID) + "/assignments/" + url.PathEscape(agentID)
}

func (h *HTTPHub) AssignSkill(ctx context.Context, credential, skillID, agentID string) error {
	if err := h.client.PutJSON(ctx, credential, skillAssignmentPath(skillID, agentID), nil, nil); err != nil {
		return fmt.Errorf("setup: cannot give the %s skill to agent %s: %w", skillID, agentID, err)
	}
	return nil
}

func agentPath(agentID string) string { return "/api/v1/agents/" + url.PathEscape(agentID) }

func (h *HTTPHub) GetAgentTools(ctx context.Context, credential, agentID string) ([]string, error) {
	var resp struct {
		EnabledTools []string `json:"enabledTools"`
	}
	if err := h.client.GetJSON(ctx, credential, agentPath(agentID), nil, &resp); err != nil {
		return nil, fmt.Errorf("setup: cannot read the tool grant of agent %s: %w", agentID, err)
	}
	return resp.EnabledTools, nil
}

func (h *HTTPHub) SetAgentTools(ctx context.Context, credential, agentID string, enabledTools []string) error {
	// A nil list would marshal as null, which the hub reads as "keep the grant".
	body := map[string][]string{"enabledTools": nonNil(enabledTools)}
	if err := h.client.PutJSON(ctx, credential, agentPath(agentID), body, nil); err != nil {
		return fmt.Errorf("setup: cannot set the tool grant of agent %s: %w", agentID, err)
	}
	return nil
}

func (h *HTTPHub) UnassignSkill(ctx context.Context, credential, skillID, agentID string) error {
	// No body: the route addresses what it removes in the path.
	if err := h.client.DeleteJSON(ctx, credential, skillAssignmentPath(skillID, agentID), nil); err != nil {
		return fmt.Errorf("setup: cannot take the %s skill from agent %s: %w", skillID, agentID, err)
	}
	return nil
}

func (h *HTTPHub) SkillExists(ctx context.Context, credential, skillID string) (bool, error) {
	var resp struct {
		ID string `json:"id"`
	}
	err := h.client.GetJSON(ctx, credential, "/api/v1/skills/"+url.PathEscape(skillID), nil, &resp)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("setup: cannot read the %s skill (the plugin needs the skills:read permission to ask): %w", skillID, err)
	}
	return true, nil
}

func (h *HTTPHub) RefreshImageTools(ctx context.Context, credential, imageID string) ([]ImageTool, []string, error) {
	var resp struct {
		Image struct {
			Tools []ImageTool `json:"tools"`
		} `json:"image"`
		Warnings []string `json:"warnings"`
	}
	path := "/api/v1/agent-images/" + url.PathEscape(imageID) + "/refresh-mcp"
	if err := h.client.PostJSON(ctx, credential, path, nil, &resp); err != nil {
		return nil, nil, fmt.Errorf("setup: cannot refresh image %s: %w", imageID, err)
	}
	return resp.Image.Tools, resp.Warnings, nil
}

func (h *HTTPHub) SetImageTools(ctx context.Context, credential, imageID string, tools []ImageTool) error {
	body := struct {
		Tools []ImageTool `json:"tools"`
	}{Tools: tools}
	path := "/api/v1/agent-images/" + url.PathEscape(imageID)
	if err := h.client.PutJSON(ctx, credential, path, body, nil); err != nil {
		return fmt.Errorf("setup: cannot set image %s's tools: %w", imageID, err)
	}
	return nil
}

func (h *HTTPHub) PluginGroups(ctx context.Context) ([]string, error) {
	// Always the plugin's own identity: this is the question "which groups may the
	// plugin act for", and a caller's credential answers a different one.
	cred, err := h.client.BackgroundCredential(ctx)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Groups []struct {
			ID string `json:"id"`
		} `json:"groups"`
	}
	if err := h.client.GetJSON(ctx, cred, "/api/v1/plugin-context", nil, &resp); err != nil {
		return nil, fmt.Errorf("setup: cannot read the plugin's groups: %w", err)
	}
	// Empty, not nil: a plugin with no group access yet is the normal state of a
	// fresh install, and this list goes to the UI as JSON — nil would be null there.
	out := make([]string, 0, len(resp.Groups))
	for _, g := range resp.Groups {
		out = append(out, g.ID)
	}
	return out, nil
}

func (h *HTTPHub) BackgroundCredential(ctx context.Context) (string, error) {
	return h.client.BackgroundCredential(ctx)
}

// ManagedBy is the author stamp the hub accepts from this plugin: "plugin-<id>".
const ManagedBy = "plugin-memory"

// ErrUnknownProvider is a provider id outside the hub's registry. The plugin refuses
// it itself, before any hub call, so the API layer can answer 400.
var ErrUnknownProvider = providerpkg.ErrUnknown

// DreamerAgent is what the wizard asks the hub to create. APIKey is the admin's
// provider key: it lives in this struct for one CreateAgent call and is never stored,
// logged or echoed — LogValue leaves it out, and no error built here carries a body.
type DreamerAgent struct {
	// Name is the agent's own name; DisplayName is what the hub shows and wins when set
	// (the hub's create body has a single "name", which is the display name).
	Name, DisplayName string
	GroupID, ImageID  string
	PersonaText       string
	Provider, Model   string
	Skills            []string
	// EnabledTools are the tool names, in the image catalog's spelling.
	EnabledTools []string
	// APIKey is excluded from JSON (json:"-") as well as from every text form below;
	// CreateAgent builds its request body by hand, so the tag costs it nothing.
	APIKey string `json:"-"`
	// CustomURL is the base URL of a "custom" provider; ignored for the others.
	CustomURL string
	// MaxOutputTokens caps one model reply; 0 is not sent, which leaves the hub's value.
	MaxOutputTokens int
}

// llmBody is the request's llm block.
func (a DreamerAgent) llmBody() map[string]any {
	llm := map[string]any{"provider": a.Provider, "model": a.Model}
	if a.MaxOutputTokens > 0 {
		llm["maxOutputTokens"] = a.MaxOutputTokens
	}
	return llm
}

// LogValue is every field but the key.
func (a DreamerAgent) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("name", a.Name), slog.String("displayName", a.DisplayName),
		slog.String("groupId", a.GroupID), slog.String("imageId", a.ImageID),
		slog.String("provider", a.Provider), slog.String("model", a.Model),
		slog.Any("skills", a.Skills), slog.Any("enabledTools", a.EnabledTools),
		slog.String("customUrl", a.CustomURL), slog.Int("maxOutputTokens", a.MaxOutputTokens), slog.Bool("apiKeySet", a.APIKey != ""),
	)
}

// String and GoString cover every fmt verb (%v, %+v, %s, %#v) and so every
// fmt.Errorf or t.Logf that is handed a DreamerAgent: the key shows only as whether
// it is set.
func (a DreamerAgent) String() string {
	return fmt.Sprintf("DreamerAgent{name=%q displayName=%q groupId=%q imageId=%q provider=%q model=%q skills=%q enabledTools=%q customUrl=%q apiKeySet=%t}",
		a.Name, a.DisplayName, a.GroupID, a.ImageID, a.Provider, a.Model, a.Skills, a.EnabledTools, a.CustomURL, a.APIKey != "")
}

func (a DreamerAgent) GoString() string { return a.String() }

// AgentLLM is an agent's model as GetAgentLLM reads it. CustomURL is set for the
// "custom" provider only.
type AgentLLM struct {
	Provider, Model, CustomURL string
}

// CronTrigger is the trigger that wakes a dreamer. Enabled is always sent: a
// zero value creates a disabled trigger.
type CronTrigger struct {
	Name, GroupID, AgentRef, Schedule, Prompt string
	Enabled                                   bool
}

// CronTriggerUpdate is the set of fields UpdateCronTrigger changes; nil means keep.
type CronTriggerUpdate struct {
	Schedule *string
	Enabled  *bool
}

// Invocation is one run of an agent as the hub lists it. Status is one of queued,
// running, success, failure, timeout; EndTime is nil until the run ends.
type Invocation struct {
	ID string
	// EventID is the hub event that caused the invocation; the console's event page is
	// keyed by it (/observability/events/{eventId}). Empty when the hub sent none.
	EventID   string
	Status    string
	StartTime time.Time
	EndTime   *time.Time
}

// Terminal reports whether the run has ended: success, failure or timeout.
func (i Invocation) Terminal() bool {
	return i.Status == "success" || i.Status == "failure" || i.Status == "timeout"
}

// invocationsLimit is the page size ListInvocations asks for.
const invocationsLimit = 20

// ErrCustomURLRequired is a "custom" provider without the base URL it needs.
var ErrCustomURLRequired = providerpkg.ErrCustomURLRequired

// ValidateProvider checks a provider id against the hub's registry (package provider)
// and that "custom" carries its URL. CreateAgent and UpdateDreamerLLM ask it before
// their own call.
func ValidateProvider(provider, customURL string) error {
	return providerpkg.Validate(provider, customURL)
}

func (h *HTTPHub) CreateAgent(ctx context.Context, credential string, req DreamerAgent) (string, error) {
	if err := ValidateProvider(req.Provider, req.CustomURL); err != nil {
		return "", err
	}
	block := providerpkg.Block(req.Provider)
	name := req.DisplayName
	if name == "" {
		name = req.Name
	}
	body := map[string]any{
		"name":         name,
		"groupId":      req.GroupID,
		"imageRef":     map[string]string{"name": req.ImageID},
		"llm":          req.llmBody(),
		"persona":      map[string]string{"text": req.PersonaText},
		"enabledTools": nonNil(req.EnabledTools),
		"skills":       nonNil(req.Skills),
		"managedBy":    ManagedBy,
	}
	if req.Provider == "custom" {
		body[block] = map[string]string{"url": req.CustomURL, "apiKey": req.APIKey}
	} else {
		body[block] = map[string]string{"apiKey": req.APIKey}
	}
	var resp struct {
		ID string `json:"id"`
	}
	// The error wraps the status only: a hub's error body is never read into it, since
	// a hub may echo the request and the request holds the key.
	if err := h.client.PostJSON(ctx, credential, "/api/v1/agents", body, &resp); err != nil {
		return "", fmt.Errorf("setup: cannot create the dreamer agent: %w", err)
	}
	if resp.ID == "" {
		return "", errors.New("setup: the hub created the dreamer agent but returned no id")
	}
	return resp.ID, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (h *HTTPHub) DeleteAgent(ctx context.Context, credential, agentID string) error {
	err := h.client.DeleteJSON(ctx, credential, "/api/v1/agents/"+url.PathEscape(agentID), nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("setup: cannot delete agent %s: %w", agentID, err)
	}
	return nil
}

func (h *HTTPHub) CreateCronTrigger(ctx context.Context, credential string, req CronTrigger) (string, error) {
	body := map[string]any{
		"name": req.Name, "groupId": req.GroupID, "agentRef": req.AgentRef,
		"schedule": req.Schedule, "prompt": req.Prompt, "enabled": req.Enabled,
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := h.client.PostJSON(ctx, credential, "/api/v1/cron-triggers", body, &resp); err != nil {
		return "", fmt.Errorf("setup: cannot create the cron trigger: %w", err)
	}
	if resp.ID == "" {
		return "", errors.New("setup: the hub created the cron trigger but returned no id")
	}
	return resp.ID, nil
}

func (h *HTTPHub) UpdateCronTrigger(ctx context.Context, credential, triggerID string, u CronTriggerUpdate) error {
	body := map[string]any{}
	if u.Schedule != nil {
		body["schedule"] = *u.Schedule
	}
	if u.Enabled != nil {
		body["enabled"] = *u.Enabled
	}
	if err := h.client.PutJSON(ctx, credential, "/api/v1/cron-triggers/"+url.PathEscape(triggerID), body, nil); err != nil {
		return fmt.Errorf("setup: cannot update cron trigger %s: %w", triggerID, err)
	}
	return nil
}

func (h *HTTPHub) UpdateDreamerLLM(ctx context.Context, credential, agentID string, req DreamerAgent) error {
	if err := ValidateProvider(req.Provider, req.CustomURL); err != nil {
		return err
	}
	body := map[string]any{
		"llm": req.llmBody(),
	}
	// The key is omitted when empty: the hub then keeps the secret it already holds.
	if req.Provider == "custom" {
		block := map[string]string{"url": req.CustomURL}
		if req.APIKey != "" {
			block["apiKey"] = req.APIKey
		}
		body[providerpkg.Block(req.Provider)] = block
	} else if req.APIKey != "" {
		body[providerpkg.Block(req.Provider)] = map[string]string{"apiKey": req.APIKey}
	}
	// The error wraps the status only, as CreateAgent's does: a hub's error body may echo
	// the request, and the request holds the key.
	if err := h.client.PutJSON(ctx, credential, "/api/v1/agents/"+url.PathEscape(agentID), body, nil); err != nil {
		return fmt.Errorf("setup: cannot update the model of agent %s: %w", agentID, err)
	}
	return nil
}

func (h *HTTPHub) GetAgentLLM(ctx context.Context, credential, agentID string) (AgentLLM, error) {
	var resp struct {
		LLM struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"llm"`
		CustomProvider struct {
			URL string `json:"url"`
		} `json:"customProvider"`
	}
	if err := h.client.GetJSON(ctx, credential, "/api/v1/agents/"+url.PathEscape(agentID), nil, &resp); err != nil {
		return AgentLLM{}, fmt.Errorf("setup: cannot read the model of agent %s: %w", agentID, err)
	}
	return AgentLLM{Provider: resp.LLM.Provider, Model: resp.LLM.Model, CustomURL: resp.CustomProvider.URL}, nil
}

func (h *HTTPHub) ListInvocations(ctx context.Context, credential, agentID string, since time.Time) ([]Invocation, error) {
	query := url.Values{
		"agent": {agentID},
		"since": {since.UTC().Format(time.RFC3339)},
		"limit": {strconv.Itoa(invocationsLimit)},
	}
	var answer struct {
		Invocations []struct {
			ID        string     `json:"id"`
			EventID   string     `json:"eventId"`
			Status    string     `json:"status"`
			StartTime time.Time  `json:"startTime"`
			EndTime   *time.Time `json:"endTime"`
		} `json:"invocations"`
	}
	if err := h.client.GetJSON(ctx, credential, "/api/v1/invocations", query, &answer); err != nil {
		return nil, fmt.Errorf("setup: cannot list the invocations of agent %s: %w", agentID, err)
	}
	out := make([]Invocation, 0, len(answer.Invocations))
	for _, i := range answer.Invocations {
		out = append(out, Invocation{ID: i.ID, EventID: i.EventID, Status: i.Status, StartTime: i.StartTime, EndTime: i.EndTime})
	}
	return out, nil
}

func (h *HTTPHub) DeleteCronTrigger(ctx context.Context, credential, triggerID string) error {
	err := h.client.DeleteJSON(ctx, credential, "/api/v1/cron-triggers/"+url.PathEscape(triggerID), nil)
	if err != nil && !IsNotFound(err) {
		return fmt.Errorf("setup: cannot delete cron trigger %s: %w", triggerID, err)
	}
	return nil
}

func (h *HTTPHub) CronTriggerExists(ctx context.Context, credential, triggerID string) (bool, error) {
	err := h.client.GetJSON(ctx, credential, "/api/v1/cron-triggers/"+url.PathEscape(triggerID), nil, nil)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("setup: cannot read cron trigger %s: %w", triggerID, err)
	}
	return true, nil
}

func (h *HTTPHub) AgentExists(ctx context.Context, credential, agentID string) (bool, error) {
	err := h.client.GetJSON(ctx, credential, "/api/v1/agents/"+url.PathEscape(agentID), nil, nil)
	if err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("setup: cannot read agent %s: %w", agentID, err)
	}
	return true, nil
}
