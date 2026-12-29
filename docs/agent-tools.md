# Agent tools

The plugin's MCP endpoint serves eleven tools: three an agent uses on its own memory, five a dreamer uses to tidy one other agent's memory, and three an operator uses to look at somebody else's. They are one endpoint and two audiences, and the difference between them is not a naming convention — it is enforced on the call.

## Names: bare here, `memory_` in AInsel

Every tool is registered by its **bare name**. The hub does the qualifying, per audience:

- **Agents** see `add_memory`, `search_memories`, `list_memories` and the five dream tools through the registry row the hub maintains for this plugin — `plugin-memory`, pointing at the hub's agent endpoint `/api/internal/plugins/memory/agent-mcp`. An agent never sees a `memory_` prefix and never needs the plugin's URL. Listing a dream tool does not make it callable: only a dreamer may call it (see [The dream tools](#the-dream-tools)).
- **Operators** see the three read tools on AInsel's own MCP server, prefixed with the plugin id: **`memory_search_agent_memories`**, **`memory_list_agent_memories`**, **`memory_get_memory_activity`**, and the six admin tools below (the hub's rule: `<pluginId>_<tool>`, dashes to underscores). The three agent tools are not on AInsel's server at all — not for an admin either.

The manifest's `mcp.audience` declares which is which, and `internal/mcp/server.go` applies the same split twice: to what `tools/list` returns, and to what `tools/call` will run.

| Call | Result |
| --- | --- |
| agent → `add_memory` / `search_memories` / `list_memories` | runs, scoped to that agent |
| bound dreamer → a dream tool | runs, against its one target |
| agent with no dream binding → a dream tool | `tool not available for this caller` |
| agent → an operator tool | `tool not available for this caller` |
| user/operator → an agent tool | `tool not available for this caller` |
| user/operator → an operator tool | runs, over the agents the caller may read |
| hub's own credential → anything | listed in full (the hub filters by audience itself); the operator tools still need a caller behind them |
| any tool, no credential forwarded | `missing caller` |

An unresolved caller is shown every tool and can use none: that is the plugin run standalone, where there is nobody's memory to scope to. The listing costs nothing because the handlers are where the identity is checked.

## Identity: an agent is its id

An AInsel agent is its **resource id** (`metadata.name`, e.g. `a-5950e4c3`). The credential the hub mints for an agent call has subject `agent:<id>`, and that id is both the scope of every read and the mem0 `user_id` the memory is stored under. It is read off the credential and never out of an argument — which is why no agent tool takes an `agent` argument at all. An agent that names another agent, in `user_id` or anywhere else, is answered about itself.

Who may reach which agent's memory, and what the concentrated mem0-admin-token risk means, is in [threat-model.md](threat-model.md).

The id comes from the hub in one of two forms: `X-Ainsel-Context` for a request made for somebody in front of a console, or `X-Ainsel-Credential` for a request made by an agent run, resolved once at `/api/v1/plugin-context` and cached for five minutes — shorter than the credential's own life, so an answer never outlives the token it describes.

Neither header is signed, so neither is believed on its own. Since `pluginApi` 1.2 the hub also signs every request it sends this plugin with an `X-Ainsel-Context-Token` (HS256, audience `memory`, key from the `ainsel-plugin-memory-key` Secret mounted at `/etc/ainsel/plugin-key`, read on every request so a rotation needs no restart). The API, setup and `/mcp` routes answer **401** to a request without a valid one, before any handler runs; there is no fallback to the unsigned header. A verified user is taken from the token. A verified agent, and the plugin's own background calls, still resolve through the credential as above: that answer is the subject their memories are filed under.

An operator's tools are the mirror image: they *do* take an `agent` argument, because the operator is asking about somebody else. That is exactly why they go through the visibility check below.

## The agent tools

Names as an agent sees them. All three are on the agent endpoint only, and all three are scoped to the calling agent with no way to widen them.

| Tool | Arguments | Answers |
| --- | --- | --- |
| `add_memory` | `content` (required, one fact, stated as a statement), `metadata` (optional object of short strings to narrow a later search by) | the memory as mem0 filed it |
| `search_memories` | `query` (required, a question or phrase, not a keyword list), `limit` (default 5, max 20) | the closest memories |
| `list_memories` | `limit` (default 20, max 100) | everything this agent stored, in mem0's order |

The limits are the tools' own, not mem0's: mem0 answers a page of whatever a caller asks for, and a page is worth bounding on the way in. `add_memory` is the only tool in this plugin that writes anything to memory; a `search_memories` call also logs each memory it returned as a recall in the plugin's own activity log, which the Memories page counts.

What an agent should do with them — search before asking or deciding, store what outlives the run, never store a secret — is the skill's job, not the descriptions'. The hub registers the manifest's one skill as `memory-usage` and serves the text from [content/skills/usage/SKILL.md](../content/skills/usage/SKILL.md).

## The dream tools

A **dreamer** is an agent bound to exactly one other agent, its **target**, and these five tools are how it consolidates the target's memories: merge what repeats, rewrite what is vague or wrong, and — last and rarely — forget what is plainly false. The binding lives in the plugin's own table (`internal/dream`) and is read on every call, so an unbind takes effect on the next one.

No dream tool takes an agent argument. The target is read from the binding of the caller's own id, and every memory id a tool is given is checked against that target before anything is written. A caller with no binding gets `tool not available for this caller`, and that refusal still leaves its row under its own id.

| Tool | Arguments | Answers |
| --- | --- | --- |
| `get_dream_context` | none | `target`; `persona` (`name`, `text`) and `personaUnavailable`, true when the persona could not be read (the dream goes on without it); `memoryCount`; `recallTrackingSince`; `recallWindowDays` (30); `forgetCapToday`; `forgottenToday` (forgets of the target, by any dreamer, in the last 24 hours); `historyYoung`, true while recall tracking began less than 30 days ago, so nothing can yet look unused |
| `list_dream_memories` | `offset` (default 0), `limit` (default 50, max 200) | `total` and a page of `memories`, each with `id`, `memory`, `createdAt`, `updatedAt`, `recalls` and `lastRecalledAt`. Oldest first, and stable within a dream. It reads at most 1000 of the target's memories (a v1 limit): a larger target is only partly visible. |
| `update_memory` | `id`, `text`, `reason` (all required) | `{"updated": id}`. Rewrites the memory in place. |
| `merge_memories` | `survivor_id`, `absorbed_ids` (one to ten, none equal to the survivor), `text`, `reason` (all required) | `{"survivor", "absorbed"}`. Rewrites the survivor with the combined `text`, then deletes each absorbed memory in turn. |
| `delete_memories` | `ids` (one or more, distinct), `reason` (required) | `{"forgotten": [...]}`. Forgets memories that are wrong. |

**The rules, which the descriptions promise and the handlers enforce:**

- **Ownership comes first.** Every id a call names is fetched from mem0 before the first write. An id that is not the target's refuses the whole call with `memory <id> is not this dream's to change`, and so does an empty id, `.`, `..`, or one mem0 does not know, so a dreamer learns nothing about ids it does not own. A call with one foreign id changes nothing.
- **Ids are compared as mem0 reports them.** The memory fetched for an id carries mem0's own id, and every later check (distinctness, recall protection) and every change row uses that one, so a variant spelling of an id cannot dodge a check. A merge whose survivor and absorbed ids name one memory is refused with `survivor_id and absorbed_ids must be distinct memories`, and a delete of ids naming one memory with `ids must be distinct memories`, in both cases before any write.
- **A reason is required** for update, merge and delete: `required argument "reason" is missing` otherwise. The reason is written to the change log with the change.
- **Every change is logged.** Each memory changed leaves one row in the plugin's `dream_changes` table: the dreamer, the target, the invocation id, the tool, the memory id, the full before-text, the after-text for a rewrite, the reason and the time. The old text of a memory is therefore never lost, though the plugin does not undo anything.
- **Merges** rewrite the survivor first, then delete the absorbed memories in order. At most ten can be absorbed in one call (`at most 10 memories can be absorbed in one merge, got N`). If a delete fails part-way, the answer names the survivor as rewritten, the memories absorbed, and those not absorbed. Merges do not count toward the forget cap.
- **Forgetting is the last step**, for memories that are wrong (contradicted or plainly false), never for memories that are merely unused. The whole `delete_memories` call is refused if:
  - any id was recalled in the last 30 days: `recalled within the last 30 days, not forgotten: <ids>`. A recall is a `search_memories` hit on that memory, so something the agent searched for recently is in use, whatever the dreamer thinks of it.
  - it would pass the **forget cap**: `forget cap reached: N of M left today`, meaning N forgets are left of today's cap of M. The cap is `max(1, total / 20)` of the target's memories, counted per target (whichever dreamer did the forgetting) over a rolling 24 hours.
  - the recall history cannot be read (`recall stats unavailable`), so protection cannot be checked.
  - the plugin has no activity log to count against (`activity log is not configured`). A forget that cannot be limited does not happen. `get_dream_context` needs the log too, for the recall start and the forgotten count; `list_dream_memories` works without it, with zero recalls.
  - the target holds no memories (`nothing to forget`).
- Forgets are serialised inside the process, so parallel delete calls cannot each read the same count. The chart runs one replica.

**What mem0 must offer.** `update_memory` and `merge_memories` call mem0's `PUT /memories/{id}`. The AInsel mem0 chart from 0.4.0 serves it, and an external mem0 must offer the same route. Against an older server those two answer `mem0 returned 405` or `mem0 returned 404` rather than changing anything. `delete_memories` calls `DELETE /memories/{id}`, which every supported mem0 (chart 0.2.2 included) serves. `get_dream_context` and `list_dream_memories` are unaffected.

## What a dream leaves in the log

A dream tool call leaves its row in the activity log under the dreamer's id, like any other call, and each change leaves a `dream_changes` row as described above. The console shows those rows per run in the invocation panel ([views](views.md#what-a-dream-run-changed)). How a dreamer is created, scheduled and torn down is in the README's [Dreaming](../README.md#dreaming) section; a dreamer is given no agent-level tool grant, which holds only while an empty grant allows every tool (ainsel #368 would change that). A call refused for being an unbound caller leaves its row too, which is how an agent probing for tools shows up.

## The operator tools

Names as AInsel's MCP server shows them. All three are read-only, and all three answer about the agents the caller is allowed to read.

| Tool | Arguments | Answers |
| --- | --- | --- |
| `memory_search_agent_memories` | `agent` (required, resource id), `query` (required), `limit` (default 5, max 20) | semantic search over one agent's memories |
| `memory_list_agent_memories` | `agent` (required), `limit` (default 20, max 100) | one agent's memories, in mem0's order |
| `memory_get_memory_activity` | `agent` **or** `invocation_id` | the memory calls of one run, or one agent's recent calls (100 rows) |

**The visibility rule, in order:** the caller is asked before mem0 is. The plugin takes the agent (or every agent the invocation belongs to) and asks the hub which of those the caller may read, in chunks of at most 500 names. An agent outside that set is never asked about — it comes back as *no results*, not as a refusal, because a refusal would confirm the agent exists and whose it is.

The deliberate information-disclosure choice behind that answer, and the read-scope table it belongs to, are recorded in [threat-model.md](threat-model.md).

`memory_get_memory_activity` is the read behind the console's views, and it is the only one of the three that reads the plugin's own log rather than mem0.

## The admin tools

The Setup and Dreaming pages' settings, over MCP. Each tool replays its `/api/setup/*` route in-process, as the caller and with the credential the hub minted for this call, so it has the route's admin gate, validation and answer — nothing is implemented twice. A user who is not an admin gets the route's `admin only`; an agent is never shown them.

| Tool | Route | |
| --- | --- | --- |
| `memory_get_settings` | `GET /api/setup/settings` | memory for all, exclusions, dreaming provider / model / schedule; `keySet`, never the key |
| `memory_update_settings` | `PUT /api/setup/settings` | only the fields given change; `exclude_add` / `exclude_remove` are deltas; `api_key` is write-only |
| `memory_get_dreaming_status` | `GET /api/setup/dreaming/status` | which agents dream, last runs, the round in progress |
| `memory_get_dreaming_metrics` | `GET /api/setup/dreaming/metrics` | optional `days` |
| `memory_run_dreaming` | `POST /api/setup/dreaming/run` | optional `agent`; otherwise every dreamer |
| `memory_get_eligibility` | `GET /api/setup/eligibility` | why an agent is or is not getting memory |

A parity test (`TestEveryAdminRouteHasAnMCPTool`) reads the routes out of `internal/api` and fails on one with neither a tool nor a stated exemption. The install wizard (`options` / `plan` / `apply` / `installs`) is exempt for now: memory for all is the MCP way to give agents memory.

## What a call leaves behind

Every call that had a caller leaves exactly one row in the plugin's activity log, answered or not — "mem0 was down" is a fact about this agent's memory that the console has to be able to show. A row holds: the agent id, the invocation id (empty when the runtime sent none), the tool, a 500-rune slice of the query or content, how many results came back, whether it worked and a short failure text. It never holds the credential that authorised the call.

The one refusal that leaves no row is a call with no caller: there is no agent to file it under, and a row about nobody is evidence of nothing.

The log is the plugin's own (SQLite on the PVC), not AInsel's and not mem0's: mem0 stores memories rather than the calls that made or found them, and AInsel's invocations do not know which of a run's tool calls were memory calls. Losing the file loses the history of use, never a memory.

## Failure answers

| Situation | The tool says |
| --- | --- |
| no credential reached the plugin | `missing caller` |
| right kind of caller, wrong audience | `tool not available for this caller` |
| an agent caller with no id in its subject | `caller has no agent id` |
| a dream tool, from an agent with no binding | `tool not available for this caller` |
| dream bindings unreadable | `dream bindings unavailable` |
| a dream's persona unreadable, or no hub | not a refusal: the answer carries `personaUnavailable: true` |
| a dream's mem0 call refused (an older mem0, a missing memory) | `mem0 returned <status>` |
| a dream's change log unreadable | `change log unavailable`, or `recall tracking unavailable` |
| `MEM0_URL` unset | `mem0 is not configured` |
| mem0 did not answer | `mem0 unreachable` (the agent tools); the JSON routes answer `502` |
| no `HUB_URL` to ask what a caller may see | `visibility is not configured` — never "everything" |
| no `DATA_DIR`, so no log to read | `the activity log is not configured` |

A plugin with no hub is not broken — it still serves its manifest and its agent tools. It is a plugin whose operator reads and console views cannot tell what there is to see, and they say that instead of guessing.
