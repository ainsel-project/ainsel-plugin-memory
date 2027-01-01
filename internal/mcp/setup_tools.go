package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/mark3labs/mcp-go/mcp"
)

// The admin tools: memory for all, exclusions, dreaming and eligibility, the settings
// the console's Setup and Dreaming pages change. Each one is its /api/setup/* route
// replayed in-process, as the caller, rather than a second implementation of it — so a
// tool is gated by the same setupGate (an admin user, with the credential the hub
// minted for them), validated by the same checks, and answers with the same view. That
// view never carries the dreaming API key: update_settings may set it, and from then on
// only keySet / keyUnreadable say anything about it.
const (
	toolGetSettings        = "get_settings"
	toolUpdateSettings     = "update_settings"
	toolGetDreamingStatus  = "get_dreaming_status"
	toolGetDreamingMetrics = "get_dreaming_metrics"
	toolRunDreaming        = "run_dreaming"
	toolGetEligibility     = "get_eligibility"
)

// setupRouteTools is which tool stands for which admin route. The parity test reads
// internal/api/setup.go and fails on a route that is neither here nor exempt there, so
// a new admin route cannot reach the console without reaching MCP too.
var setupRouteTools = map[string]string{
	"GET /api/setup/settings":         toolGetSettings,
	"PUT /api/setup/settings":         toolUpdateSettings,
	"GET /api/setup/dreaming/status":  toolGetDreamingStatus,
	"GET /api/setup/dreaming/metrics": toolGetDreamingMetrics,
	"POST /api/setup/dreaming/run":    toolRunDreaming,
	"GET /api/setup/eligibility":      toolGetEligibility,
}

// Option configures NewHandler beyond what every endpoint needs.
type Option func(*handlerOptions)

type handlerOptions struct {
	setup http.Handler
}

// WithSetup hands the endpoint the plugin's /api/setup handler, which the admin tools
// replay their routes against. Without it the admin tools are still listed — the
// manifest names them — and answer that settings are unavailable.
func WithSetup(setup http.Handler) Option {
	return func(o *handlerOptions) { o.setup = setup }
}

// setupTools answers the admin tools from the setup handler.
type setupTools struct {
	setup http.Handler
}

func getSettingsTool() mcp.Tool {
	return mcp.NewTool(toolGetSettings,
		mcp.WithDescription("Read the memory plugin's platform-wide settings: memory for all agents and its exclusions, and dreaming (on/off, provider, model, custom URL, output limit, schedule). Admins only. The dreaming API key is never returned; keySet says whether one is stored."),
		readOnlyHints(),
	)
}

func updateSettingsTool() mcp.Tool {
	return mcp.NewTool(toolUpdateSettings,
		mcp.WithDescription("Change the memory plugin's platform-wide settings. Admins only. Give only the fields to change; every other field keeps its value. Validated exactly like the console's Setup page: turning dreaming on needs a provider, a model and an API key, and changing the provider needs a new key. Answers with the settings as stored, without the key."),
		mcp.WithBoolean("memory_all", mcp.Description("Give every agent the platform can see memory, except the excluded ones.")),
		mcp.WithArray("exclude_add", mcp.WithStringItems(), mcp.Description("Agent ids to exclude from memory for all, e.g. a-5950e4c3.")),
		mcp.WithArray("exclude_remove", mcp.WithStringItems(), mcp.Description("Agent ids to stop excluding.")),
		mcp.WithBoolean("dreaming_on", mcp.Description("Switch dreaming (scheduled memory consolidation) on or off.")),
		mcp.WithString("provider", mcp.Description("The dreaming model's provider, as the Setup page lists it.")),
		mcp.WithString("model", mcp.Description("The dreaming model.")),
		mcp.WithString("custom_url", mcp.Description("Base URL for a custom, OpenAI-compatible provider.")),
		mcp.WithNumber("max_output_tokens", mcp.Description("Most tokens one reply of the dreaming model may use, thinking included. At least 1024; 0 leaves the hub's default.")),
		mcp.WithString("api_key", mcp.Description("The provider's API key. Write-only: it is sealed and never shown again.")),
		mcp.WithString("frequency", mcp.Description("How often dreaming runs: daily, every-2-days or weekly.")),
		mcp.WithString("start_time", mcp.Description("When a round starts, HH:MM.")),
		mcp.WithNumber("start_weekday", mcp.Description("For weekly dreaming, the weekday a round starts, 0 = Sunday.")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithOpenWorldHintAnnotation(false),
	)
}

func getDreamingStatusTool() mcp.Tool {
	return mcp.NewTool(toolGetDreamingStatus,
		mcp.WithDescription("Read dreaming's status: which agents have a dreamer, each one's last run, and the round in progress. Admins only."),
		readOnlyHints(),
	)
}

func getDreamingMetricsTool() mcp.Tool {
	return mcp.NewTool(toolGetDreamingMetrics,
		mcp.WithDescription("Read dreaming's metrics over a recent window: rounds, memories merged and forgotten, cost. Admins only."),
		mcp.WithNumber("days", mcp.Description("How many days back to count. Defaults to the console's window.")),
		readOnlyHints(),
	)
}

func runDreamingTool() mcp.Tool {
	return mcp.NewTool(toolRunDreaming,
		mcp.WithDescription("Start a dreaming round now, for every dreamer or for one agent's. Admins only. A round can merge and forget memories, within the plugin's bounded-write limits."),
		mcp.WithString("agent", mcp.Description("Run only this agent's dreamer, by resource id. Omit to run every dreamer.")),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	)
}

func getEligibilityTool() mcp.Tool {
	return mcp.NewTool(toolGetEligibility,
		mcp.WithDescription("Say, for every agent, whether it gets memory and if not why (excluded, no group access, …). Computed live from the hub. Admins only."),
		readOnlyHints(),
	)
}

func (t setupTools) getSettings(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return t.replay(ctx, http.MethodGet, "/api/setup/settings", nil, nil), nil
}

// updateSettings sends only the arguments that were given: the route reads an absent
// field as "keep", and an argument the tool invented a default for would overwrite the
// stored value.
func (t setupTools) updateSettings(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if refused := refuseNonUser(ctx); refused != nil {
		return refused, nil
	}
	args := req.GetArguments()
	body := map[string]any{}
	for arg, field := range map[string]string{
		"memory_all": "memoryAll", "exclude_add": "excludeAdd", "exclude_remove": "excludeRemove",
		"dreaming_on": "dreamingOn", "provider": "provider", "model": "model", "custom_url": "customUrl", "max_output_tokens": "maxOutputTokens",
		"api_key": "apiKey", "frequency": "frequency", "start_time": "startTime", "start_weekday": "startWeekday",
	} {
		if v, ok := args[arg]; ok && v != nil {
			body[field] = v
		}
	}
	if len(body) == 0 {
		return mcp.NewToolResultError("give at least one setting to change"), nil
	}
	if wd, ok := body["startWeekday"].(float64); ok {
		if wd != float64(int(wd)) {
			return mcp.NewToolResultError("start_weekday must be a whole number"), nil
		}
		body["startWeekday"] = int(wd)
	}
	if n, ok := body["maxOutputTokens"].(float64); ok {
		if n != float64(int(n)) {
			return mcp.NewToolResultError("max_output_tokens must be a whole number"), nil
		}
		body["maxOutputTokens"] = int(n)
	}
	return t.replay(ctx, http.MethodPut, "/api/setup/settings", nil, body), nil
}

func (t setupTools) getDreamingStatus(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return t.replay(ctx, http.MethodGet, "/api/setup/dreaming/status", nil, nil), nil
}

func (t setupTools) getDreamingMetrics(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query := url.Values{}
	if days, ok := req.GetArguments()["days"].(float64); ok {
		query.Set("days", strconv.Itoa(int(days)))
	}
	return t.replay(ctx, http.MethodGet, "/api/setup/dreaming/metrics", query, nil), nil
}

func (t setupTools) runDreaming(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	body := map[string]any{}
	if agent := req.GetString("agent", ""); agent != "" {
		body["agentId"] = agent
	}
	return t.replay(ctx, http.MethodPost, "/api/setup/dreaming/run", nil, body), nil
}

func (t setupTools) getEligibility(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return t.replay(ctx, http.MethodGet, "/api/setup/eligibility", nil, nil), nil
}

// replay sends one admin route the request the console would have sent, as the caller
// on the tool's context, and turns its answer into the tool's. The credential is the
// one the hub minted for this MCP call, so every hub read the route makes is made as
// this admin — never as the plugin, whose identity sees everything.
func (t setupTools) replay(ctx context.Context, method, path string, query url.Values, body map[string]any) *mcp.CallToolResult {
	if refused := refuseNonUser(ctx); refused != nil {
		return refused
	}
	caller, _ := hub.CallerFromContext(ctx)
	if t.setup == nil {
		return mcp.NewToolResultError("settings unavailable")
	}
	credential := hub.CredentialFromContext(ctx)
	if credential == "" {
		return mcp.NewToolResultError("missing credential")
	}

	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return mcp.NewToolResultError("could not encode the request")
		}
	}
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return mcp.NewToolResultError("could not build the request")
	}
	// The route reads the caller and the credential off the request, as the hub left
	// them. The caller is the one this endpoint already resolved for the MCP call, so
	// the route judges it by exactly what the tool filter did.
	encoded, err := json.Marshal(caller)
	if err != nil {
		return mcp.NewToolResultError("could not encode the caller")
	}
	r.Header.Set("X-Ainsel-Context", base64.RawURLEncoding.EncodeToString(encoded))
	r.Header.Set("X-Ainsel-Credential", credential)
	if payload != nil {
		r.Header.Set("Content-Type", "application/json")
	}

	rec := &recorder{header: http.Header{}, status: http.StatusOK}
	t.setup.ServeHTTP(rec, r)
	if rec.status >= 200 && rec.status < 300 {
		return mcp.NewToolResultText(rec.body.String())
	}
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(rec.body.Bytes(), &answer) == nil && answer.Error != "" {
		return mcp.NewToolResultError(answer.Error)
	}
	return mcp.NewToolResultError(fmt.Sprintf("the setup route answered %d", rec.status))
}

// refuseNonUser is the operator tools' rule (memoryTools.operatorCaller): only a person.
// The hub's own lister is shown every tool so that listing works, and this is where its
// call stops; the route then decides whether that person is an admin. Checked before an
// argument is read, so a caller who may not call the tool learns nothing about its input.
func refuseNonUser(ctx context.Context) *mcp.CallToolResult {
	caller, ok := hub.CallerFromContext(ctx)
	if !ok {
		return mcp.NewToolResultError("missing caller")
	}
	if caller.Kind != "user" {
		return mcp.NewToolResultError("tool not available for this caller")
	}
	return nil
}

// recorder is the smallest ResponseWriter a replayed route can answer into.
type recorder struct {
	header      http.Header
	status      int
	wroteHeader bool
	body        bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = status, true
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(b)
}
