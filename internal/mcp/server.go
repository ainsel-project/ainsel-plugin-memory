// Package mcp is the plugin's MCP endpoint: the tools the plugin offers to the
// agents that call it, over the MCP streamable-HTTP transport. internal/server
// mounts it at /mcp without a method pattern, so the transport's GET, POST and
// DELETE requests on that one path all reach it.
package mcp

import (
	"context"
	"net/http"

	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/caller"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// pluginName is the MCP server identity: the plugin id, spelled here rather than
// read from the manifest (only the version comes from there). It has to equal the
// manifest's id, which is also the prefix AInsel puts on tool names — rename the
// plugin, rename this.
const pluginName = "memory"

// NewHandler builds the MCP endpoint: the plugin's tools over the streamable-HTTP
// transport, mounted as a plain http.Handler. StateLess mode keeps no session
// between requests, which is what a plugin behind a load balancer needs — any
// replica can answer any request.
//
// Every tool is registered for every caller, whatever kind they are: the
// hub lists a plugin's tools with the plugin's background credential and filters them
// by the manifest's mcp.audience itself, so a tool set that appeared only for some
// callers would look to the hub like a plugin with no tools at all. Which of them one
// caller is shown — and may call — is the filter below; what a caller may actually reach
// is the handlers' decision too, and they re-check the caller's kind.
//
// version is the plugin's version, taken from the parsed manifest, so the endpoint
// reports the same version the manifest and the API do.
//
// res answers who is calling, and may be nil — that is a plugin with no hub to ask:
// the caller is then whatever the hub already wrote on the request, and a call that
// carries nothing is refused by the tools. mem is the mem0 server the memories live on
// (nil when MEM0_URL is unset, where every call comes back as a tool error rather than
// as an empty memory), and log is where every call leaves its row. vis answers which agents a
// caller may read — the question an operator's read has to ask before it reads anything. A nil
// vis is a plugin with nobody who could answer one, which the operator's tools refuse rather
// than answer as "everything". binds says which agent each dreamer dreams for, and personas
// reads that agent's persona; either may be nil (no dreamers, no persona in the context).
func NewHandler(version string, res caller.Resolver, mem *mem0.Client, log *activity.Store, vis visibility.Checker, binds *dream.Store, personas PersonaReader, excl ExclusionReader, opts ...Option) http.Handler {
	s := mcpserver.NewMCPServer(pluginName, version,
		mcpserver.WithToolCapabilities(false),
		// The audience is a filter rather than a second endpoint: the context the
		// transport builds for a request already carries the resolver's answer, and a
		// filter is applied to tools/list and to tools/call alike — so a tool a caller
		// is not shown is not one they can call either.
		mcpserver.WithToolFilter(toolsForCaller),
	)

	tools := memoryTools{mem: mem, log: log, vis: vis, binds: binds, personas: personas, excl: excl}
	s.AddTool(addMemoryTool(), tools.add)
	s.AddTool(searchMemoriesTool(), tools.search)
	s.AddTool(listMemoriesTool(), tools.list)
	s.AddTool(searchAgentMemoriesTool(), tools.searchAgent)
	s.AddTool(listAgentMemoriesTool(), tools.listAgent)
	s.AddTool(getMemoryActivityTool(), tools.activity)
	s.AddTool(getDreamContextTool(), tools.getDreamContext)
	s.AddTool(listDreamMemoriesTool(), tools.listDreamMemories)
	s.AddTool(updateMemoryTool(), tools.updateMemory)
	s.AddTool(mergeMemoriesTool(), tools.mergeMemories)
	s.AddTool(deleteMemoriesTool(), tools.deleteMemories)

	var o handlerOptions
	for _, opt := range opts {
		opt(&o)
	}
	admin := setupTools{setup: o.setup}
	s.AddTool(getSettingsTool(), admin.getSettings)
	s.AddTool(updateSettingsTool(), admin.updateSettings)
	s.AddTool(getDreamingStatusTool(), admin.getDreamingStatus)
	s.AddTool(getDreamingMetricsTool(), admin.getDreamingMetrics)
	s.AddTool(runDreamingTool(), admin.runDreaming)
	s.AddTool(getEligibilityTool(), admin.getEligibility)

	return mcpserver.NewStreamableHTTPServer(s,
		mcpserver.WithStateLess(true),
		// The hub leaves the caller's context and the invocation id on the request it
		// proxies, and the transport builds a tool call's context from that request —
		// so both ride along to the tool, where only a context is handed over.
		mcpserver.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
			return requestContext(res, ctx, r)
		}),
	)
}

// requestContext carries the caller, the credential and the invocation onto a tool call's
// context. Reading what the hub left is all this does: a value that cannot be used leaves the
// context as it came, because a caller must not lose a tool call over a header the hub
// wrote. A user's call has a caller and no invocation; an agent's has the invocation
// and, at most, a credential.
//
// The resolver is what turns a credential into a caller: the context header answers on
// the console path, and a credential — an agent run, or the hub's own lister — is
// asked about at the hub, once per credential while the answer holds. That answer gets
// read for a tools/list too, where nothing uses it; the cache is what makes that cheap.
//
// The credential is staged because the visibility check a tool makes has to go back to the hub
// as the caller it is about — and the bearer that arrived with the request is the only identity
// it can be asked with, since the plugin's own would see every agent.
func requestContext(res caller.Resolver, ctx context.Context, r *http.Request) context.Context {
	if res != nil {
		if caller, ok := res.Resolve(ctx, r); ok {
			ctx = hub.WithCaller(ctx, caller)
		}
	} else if caller, ok := hub.CallerFromRequest(r); ok {
		// No resolver means nothing can be asked of a hub, so only a caller the hub
		// already wrote on the request is an answer.
		ctx = hub.WithCaller(ctx, caller)
	}
	if credential := hub.CredentialFromRequest(r); credential != "" {
		ctx = hub.WithCredential(ctx, credential)
	}
	// InvocationIDFromRequest has already matched the header against the shape the hub
	// sends, so a value that is really a blob never rides along to a log line.
	if id := hub.InvocationIDFromRequest(r); id != "" {
		ctx = hub.WithInvocationID(ctx, id)
	}
	return ctx
}

// -- who is shown which tool --------------------------------------------------------

// The audiences a tool belongs to, and the tools in each. Every tool the endpoint
// registers belongs to exactly one: the audience is what a caller is shown, and a tool in
// neither is shown to nobody but the hub.
//
// Names rather than something carried on the tool itself, because the audience is the
// plugin's decision — and a listing a client can read is not where a plugin wants its
// access rules to live.
var (
	// agentToolNames are the three memory tools and the five dream tools, each scoped to
	// the agent that calls it.
	agentToolNames = map[string]bool{
		toolAddMemory:      true,
		toolSearchMemories: true,
		toolListMemories:   true,

		// The dream tools are listed to every agent but answered only to a dreamer: the
		// manifest's audience is by kind, and which agents dream is the binding table's
		// say, read on each call by the handler.
		toolGetDreamContext:   true,
		toolListDreamMemories: true,
		toolUpdateMemory:      true,
		toolMergeMemories:     true,
		toolDeleteMemories:    true,
	}

	// operatorToolNames are the tools an operator may call: the three reads over another
	// agent's memory, every one of them filtered through what the hub says this caller may
	// see. None of them writes — operators never change a memory; only a bound dreamer's dream tools do.
	//
	// The admin tools are listed to every user too, like the console lists the Setup page
	// to nobody but admins: the route each one replays refuses a caller who is not an
	// admin (setupGate), so the listing is not where that line is drawn.
	operatorToolNames = map[string]bool{
		toolSearchAgentMemories: true,
		toolListAgentMemories:   true,
		toolGetMemoryActivity:   true,

		toolGetSettings:        true,
		toolUpdateSettings:     true,
		toolGetDreamingStatus:  true,
		toolGetDreamingMetrics: true,
		toolRunDreaming:        true,
		toolGetEligibility:     true,
	}
)

// toolsForCaller is the endpoint's audience filter: what one caller is listed, and what
// that caller is allowed to call — the transport applies a filter to both.
//
// Three of its answers are load-bearing:
//   - An agent gets the agent tools, the only ones it may use.
//   - The hub's own kind gets every tool. The hub's aggregator lists a plugin's tools on
//     the plugin's background credential and filters them by the manifest's mcp.audience
//     itself, so answering this caller with nothing would take the agent tools out of
//     every agent's list.
//   - A caller nobody resolved gets every tool too. That is the plugin run standalone and
//     anything that only wants to know what the plugin offers, and it costs nothing: the
//     handlers refuse a call with no caller in front of it.
//
// Everyone else — an operator, or a kind this plugin does not name — is offered the tools
// of their own audience: an operator the three read-only views over the agents they were
// granted, an unknown kind nothing.
func toolsForCaller(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	caller, ok := hub.CallerFromContext(ctx)
	if !ok {
		return tools
	}
	switch caller.Kind {
	case "agent":
		return keepTools(tools, agentToolNames)
	case "user":
		return keepTools(tools, operatorToolNames)
	case "plugin":
		return tools
	default:
		// A kind with no audience of its own gets no tools. The hub defines user, agent
		// and plugin today; reading an unknown kind as the most permissive thing it
		// might mean would be handing it the agent tools.
		return nil
	}
}

// keepTools returns the tools named in keep, in the order they were offered.
func keepTools(tools []mcp.Tool, keep map[string]bool) []mcp.Tool {
	kept := make([]mcp.Tool, 0, len(keep))
	for _, tool := range tools {
		if keep[tool.Name] {
			kept = append(kept, tool)
		}
	}
	return kept
}
