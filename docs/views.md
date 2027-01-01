# Views

Six console views, built from the console's own primitives and rendered only inside a console. Three show what memory exists and how it has been used — never an editor for it, because operators and normal agents never change a memory; only a bound dreamer's dream tools do. The Setup page wires agents up: it changes which images carry the plugin's rows, not what any agent remembers. The Dreaming page configures dreaming as one setting and shows what it did.

| Where | What it answers |
| --- | --- |
| `/p/memory` — the **Memories** page (manifest page `/`, section *Observability*) | what one agent has remembered, listed or searched |
| `/p/memory/setup` — the **Setup** page (manifest page `/setup`, visibility `admin`) | which agents the wizard could wire, what wiring them would change, and what is wired now |
| `/p/memory/dreaming` — the **Dreaming** page (manifest page `/dreaming`, visibility `admin`) | whether and how dreaming runs, where the queue stands, and what the last nights merged, sharpened and forgot |
| `invocation.panel` on an AInsel run page | what that run did with its memory |
| `persona.panel` on an AInsel persona page | how the agents using this persona use memory |
| `agent.panel` on an AInsel agent page | that agent's memories, searchable |

Nothing here is reachable standalone. The console reaches a plugin's API only through the hub proxy at `/api/v1/plugins/memory/api/<rest>`, and that trip is what puts a caller and a credential on the request: `docker run` the image and the routes answer nothing, because there is no caller to answer as. Seeing the views means AInsel's [development loop](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md#the-development-loop).

## /p/memory — the memories page

An agent picker, a search box, and the register table.

The picker is `/api/summaries`: **every** agent the caller may read, from the hub's list rather than from the activity log, so an agent that has never touched memory appears too — marked `no memory use` in the option, so choosing it is a decision rather than a guess. Choosing an agent lists its memories; typing and searching asks the same route with `q`, which answers the way `search_memories` would (with a relevance on each row, which a listed memory has none of — `null`, not `0`). Memory content renders as markdown, because that is what mem0 stores. A **Recalled** column says how often the agent's own `search_memories` has handed each memory back and when it last did — `Never recalled` for a memory that has existed since recall tracking began and never has been, and `Not recalled since <date>` for one older than the tracking start (or undated), because recalls before that were never recorded.

The picker is a snapshot, and a snapshot goes stale, so the page keeps it honest: focusing the `Agent` select re-asks `/summaries` (one read per reach, not per keystroke), and a choice that has left the refreshed list is dropped — the register cleared with it, because rows under a picker that no longer offers their agent read as another agent's history. A stale id cannot come out of the activity log either: `/api/summaries` names only the agents on the hub's list, and counts the log over exactly those, so a row left behind by a deleted agent is never an option. The same rule holds for whatever `?agent=` a request to `/api/memories` arrives with (the page itself restores no selection from the URL): an agent that passes the visibility check but is not on the hub's list gets **the same empty answer an unknown agent gets, with mem0 never asked** — the hub's visibility route answers from the grant alone, so visibility is not proof the agent still exists. (A plugin run with no hub has no list to be absent from, and answers from visibility alone.) What the picker does *not* filter on is readiness: a dormant agent — scaled to zero, `signInRequired`, a job with nothing in flight — still owns memories, and hiding it would hide the thing the page is for.

## The slots

A slot is named in the manifest (`ui.slots`) and filled by the export of the same name; the console hands it the record it is rendered under.

- **`invocation.panel`** (`MemoryInvocationPanel`, props `invocationId`, `agentName`) — the searches, stores and lists one run made, each with the query or content it asked with and how much came back. A run has one agent, so the agent is not a column; a failed call is a Notice inside the slot, never a throw, which would take the rest of the run's page into the error boundary.
- **`persona.panel`** (`MemoryPersonaPanel`, props the persona's id) — one summary row per agent using the persona, so a persona that never uses memory is visible as such rather than as an absent section. Agents come from the hub (see the persona note below).
- **`agent.panel`** (`MemoryAgentPanel`, props `agentName` — the agent's resource id, as the agent workspace passes it) — the Memory tab on an agent's page: the same register as the Memories page (`MemoryList`), read through `GET /api/memories` with the caller's visibility check, with search (`q`) and **Show more** raising `limit` by 20 up to the route's cap of 100. An empty unfiltered list for an **admin** asks `GET /api/setup/eligibility` and names the reason (excluded, no group access, dreamer, managed elsewhere, no image); everyone else, who may not read that route, gets the plain empty state. A failed read is a Notice inside the slot, never a throw.

## /p/memory/setup — the setup wizard

Admin-only — the manifest marks the page `visibility: "admin"` so the console only shows it to a site administrator, and every route behind it re-checks that itself: a caller who is not a user's admin is a `403`, whatever the console showed.

Three moments on one screen. The **picker** lists the agents the caller can read that sit in a group the plugin may act for — the options route drops the others, since an agent outside the plugin's groups is one the plan must block — each with the image wiring would attach to, the group whose grant the plugin needs, and whether a wiring already exists. (A wired agent whose group grant was later revoked is gone from the picker but stays in the installs table, so **Remove** stays available for it.) The **preview** is the plan: the ops an apply would make, with the plan's own reason per op, plus warnings (a shared image, say) and blocks (no image, group not granted to the plugin, caller cannot write that group — a block that never applies to a site admin, since the hub grants admins write in every group). **Apply** re-reads and re-plans before it writes — the same `Plan` function the preview ran — so what was shown is what gets done, and a state that moved since the preview fails closed rather than writing half of it. One blocked agent refuses the whole batch: the pick was made as a whole.

The writes are additive, and they go to two different places. The image's `mcpServers` is read and written back with `plugin-memory` appended — a full-list update, never anything removed, and the image's env (where its secrets are) is never read or sent. Tools listed by the refreshed catalog are switched on through the whole catalog the same way. The skill is not an image field: since the hub's [`530070a`](https://github.com/ainsel-project/ainsel/commit/530070a) retired `AgentImage.spec.enabledSkills`, `memory-usage` is granted to the picked agent alone, by `PUT /api/v1/skills/memory-usage/assignments/{agentId}` with no body, where `{agentId}` is the agent's **resource id** — the route segment is spelled `{agentName}` and takes the id, not the display name, and the wrong one is a `404`. The hub has to be at or past [`f610c3d`](https://github.com/ainsel-project/ainsel/commit/f610c3d) (release `v0.3.0`) for that call to be allowed at all: its route table used to send every write under `/api/v1/skills` to `skills:write`, including the assignment routes, while the handler authorises an assignment as the agent write it is — the table answered first, and a plugin approved for exactly this manifest's permissions was refused before the handler ran. That pairing is checked in the source rather than on a running hub: `hub_routes_test.go` reads every hub path the plugin calls out of the calls themselves, asks the hub's own route table what each costs, and requires the shipped manifest to declare it. A plan that would send `enabledSkills` is the silent failure this shape exists to prevent, and a test pins that no request in apply, loop or remove names it. Each wiring leaves a row in the installs table (the same SQLite file as the activity log) recording *what this wiring added*, so **Remove** takes back exactly that: a server the wiring found already there is left, and so is one another agent's wiring still claims on the shared image — while the skill, which is never shared, comes off the one agent it was granted to. A grant that cannot be taken back because its agent or its skill row is already gone (a `404`) counts as taken back: the row still clears, because a remove that failed there could never be completed from the wizard. A grant the hub **refused** (a `403` or `401`) is the opposite case — a refusal, not an absence: a remove refused there keeps its row to be tried again, and a grant refused on the way in is written on the row as its drift — `cannot grant the memory-usage skill: hub refused (403)` — by the apply and by **Repair** as much as by the loop, because the request error is gone once the page reloads and the row is what the operator still has when they come back.

Behind the table runs the re-apply loop: once at startup and every ten minutes, on the plugin's background identity, it puts back the manifest's rows on any wired agent that lost them — the image's MCP row from the image, the skill grant on the agent (an image recreated from the registry, an agent re-registered, say). What it writes on the row is one of four things, and the rule is that the row never shows an older answer than the last pass that could answer: a grant the hub refused this pass (the refusal text, and the pass is stamped); a correction it made (the corrections, stamped); a pass that verified everything it owed (an empty drift — "looked, nothing had moved", stamped); or a pass that could not run a check it owed — the image gone, the agent missing from the list, the hub unable to answer, or answering with anything that is not a refusal (the row keeps what the last pass left on it, including a refusal, and `LastReconcile` does not move, because a pass that could not look did not look). A drift line written by the image-era grant — `re-enabled the memory-usage skill`, a correction no build of this plugin can make again — is dropped from the row by the first pass that reads it, even a pass that writes nothing else. It reads the agent list once per pass and skips an agent that is not in it, rather than writing blind against an id its install row happens to remember. It asks once per pass whether the hub has the `memory-usage` skill row at all, and with no answer — no row, or no `skills:read` to ask with — it skips the skill half of the pass rather than 404-ing a grant for every wired agent on every pass; the image half is kept either way. It never removes anything — removal is the wizard's, made by an admin, recorded in the row.

## Routes

All four are GETs under the manifest's `api.basePath` (`/api`), all of them a read made **as the caller who asked** — the credential that arrived on the request is the one sent to the hub, never the plugin's own. (The setup routes below are the exception to the read-only rule, and they are made as the admin who asked too.)

| Route | Arguments | Answers |
| --- | --- | --- |
| `/api/memories` | `agent` (required), `q` (optional search), `limit` (default 20, max 100) | one agent's memories, plus the agent echoed back so an empty list still says whose it is. An agent the caller may read but the hub no longer lists is the same empty answer, and mem0 is not asked |
| `/api/summaries` | `since` (optional: `7d` or RFC3339) | every readable agent's `agent` (its id, the identity), `name` (the hub's display name, a label only; empty when it has none), `searches` / `stores` / `lists` / `lastUsed`, and the window the counts cover (`null` for all history) |
| `/api/invocations/{id}/activity` | — | one run's memory calls, and `source`: `plugin` or `transcript` |
| `/api/personas/{id}/summary` | `since` (optional) | a summary row per agent using that persona, the same shape as `/api/summaries` rows (`name` included) |

Page sizes are the tools' own: the console never gets a bigger answer than a tool would have produced for the same question. `since` is a window on the counts, not a filter on what exists — with no `since` the counts cover the whole log, and the reply echoes what it covered.

### Memory for all agents

Above the picker, the **Memory for all agents** switch (admin only) saves through `PUT /api/setup/settings` and then re-reads the installs, settings and eligibility. Under it, a collapsible **Not getting memory (n)** list shows each agent the plugin will not give memory, with its reason (`dreamer`, `managed elsewhere`, `no group access`, `excluded`, `no image`); an `excluded` row has an **Include again** button. Each row of the installs table, and each picker row for an agent not yet excluded, has an **Exclude** action, which asks first and then adds the agent to the excluded list; the plugin's memory tools refuse its calls from then on, while its wiring stays. Exclude and Include again send deltas (`excludeAdd`, `excludeRemove`) that the backend applies to the stored list, never a whole list rebuilt in the page. Settings and eligibility load separately: a failed eligibility read still shows the switch, and while the settings have not loaded the page shows the error and offers no switch, Exclude or Include again. While the switch is on, **Remove** asks first, because the backend also excludes the agent (the response carries `"excluded": true`); when the agent has a dreamer (it is listed by `GET /api/setup/dreaming/status`) it asks too, saying the dreamer is removed as well. Routes, admin-gated: `GET /api/setup/settings`, `PUT /api/setup/settings` (`memoryAll`, `excluded` as a full replace, `excludeAdd`, `excludeRemove`, all optional; body at most 64 KiB), `GET /api/setup/eligibility`. See the README's [Memory for all agents](../README.md#memory-for-all-agents).

## /p/memory/dreaming — the Dreaming page

Admin-only, like every route behind it (`visibility: "admin"` in the manifest; the routes answer `403` to anyone else). Dreaming is one setting, so the page has no per-agent switches and names no dreamer agent or trigger; how it works underneath is in the README's [Dreaming](../README.md#dreaming) section.

- **Settings.** The **Dreaming** switch; the provider, model and (for `custom`) URL; the API key; the frequency (Daily, Every 2 days, Weekly), the start time and, for weekly, the weekday; Save. Start time and weekday are shown in the viewer's local time and converted to UTC on save, which is what the plugin stores. While the settings name no provider the provider box is empty (`Choose…`) and a save sends none. The key box is write-only: it shows `•••• set` when a key is stored, an empty box keeps it, and a typed key is sent once and cleared whatever the answer.
- **Banners.** `Dreaming needs the plugin's encryption key — see README › Dreaming key.` when the plugin has no encryption key (`dreamingKeyConfigured` is false); `The stored key can't be read any more — enter it again.` when the stored key no longer opens (`keyUnreadable`); `Enter the key to cover new agents.` when dreaming is on with no key stored.
- **Run now** starts a round; it is disabled while dreaming is off. Beside it the page shows `Next round: <local time>` or, during a round, `Round: done/total`. The queue is re-read over HTTP when the status socket sends a change. Consoles without `api.openWebSocket`, and sockets that fail or close, use the 15-second polling fallback.
- **Metrics** over the last 30 nights: totals (Runs, Merged, Sharpened, Forgotten, Timed out), a stacked bar per night in plain SVG with a legend, and a per-agent table: State (`queued #n`, `starting…`, `dreaming since hh:mm`, or the last result), Last run (when it ended and how long it took, linked to the run's event page `/observability/events/{eventId}`, where the [invocation panel](#what-a-dream-run-changed) lists its changes; no link when the hub named no event), Memories (now, and the change over the window), Merged / Sharpened / Forgotten, Recalled %, and the actions **Run now** (moves the agent to the front of the queue) and **Exclude** (the same exclusion as on the Setup page, after a confirm that says the agent's memory tools are refused and its dreamer is removed).

### Dreaming routes

All admin-gated like the setup routes. Dreaming is configured through the settings route; there are no per-agent dreaming routes.

| Route | Arguments | Answers |
| --- | --- | --- |
| `GET /api/setup/settings`, `PUT /api/setup/settings` | PUT: any of `memoryAll`, `excludeAdd`, `excludeRemove`, `dreamingOn`, `provider`, `model`, `customUrl`, `maxOutputTokens` (at least 1024, `0` for the hub's default), `apiKey` (write-only, never echoed), `frequency`, `startTime` (UTC `HH:MM`), `startWeekday` (0 is Sunday) | the settings view: the fields above (never the key) plus `keySet`, `dreamingKeyConfigured`, `keyUnreadable`. `400` names the field that cannot hold (`apiKey is required when the provider changes` when a stored key would be carried to another provider), `409 dreaming key not configured` when the plugin cannot seal a key, `409 dreaming settings are being adopted from existing dreamers; try again shortly` for a provider sent while the settings name none and dreamers exist |
| `POST /api/setup/dreaming/run` | `{agentId?}` | `202 {queued: true}`; `409 dreaming is off`; `404 the agent has no dreamer` |
| `GET /api/setup/dreaming/status` | — | each dreamed agent's queue state (`idle`, `queued`, `starting`, `dreaming`) and last run (`outcome`, `startedAt`, `endedAt`, `durationSeconds`, null while running or never started, `invocationId`, `eventId`), `nextRoundAt` and `currentRound` |
| `GET /api/setup/dreaming/status/ws` | WebSocket upgrade | after the same admin gate, a `{"type":"dreaming-status-changed"}` invalidation frame after committed queue/run/round or settings changes; status data is read separately from the HTTP route |
| `GET /api/setup/dreaming/metrics` | `days` (default 30, max 90) | the window's totals, a night per day and a row per agent, from the plugin's own tables (mem0 is not asked) |

### Setup routes

Six routes under `/api/setup/`, every one gated first: no credential is a `401`, and a caller who is not a user's admin is a `403` — the plugin's own background identity never answers these routes, only the loop uses that. The hub calls a route makes carry the requesting admin's credential, so the hub's own group checks apply to the person pressing the button.

| Route | Arguments | Answers |
| --- | --- | --- |
| `GET /api/setup/options` | — | the picker (agents in a group the plugin may act for, with image, group, installed flag), the groups the plugin may act for, and the installs table |
| `POST /api/setup/plan` | `{agentIds}` | the plan: ops, warnings, blocking — writes nothing |
| `POST /api/setup/apply` | `{agentIds}` | re-plans, refuses if anything blocks (`400` with the reasons), else applies and answers the ops and one outcome per agent |
| `GET /api/setup/installs` | — | the installs table as the store keeps it |
| `POST /api/setup/installs/{agentId}/repair` | — | re-apply one wired agent now; `404` if this plugin never wired it |
| `POST /api/setup/installs/{agentId}/remove` | — | take back exactly what the wiring added, and the agent's dreamer with it; `404` if there is no row |

An empty or missing `agentIds` is a `400` — "apply nothing" must not read as a silent success. A blocked apply is a `400` whose message carries the plan's blocking lines, including the admin action that clears them ("Grant the group under Plugins → Memory → Group Access…").

## What a caller may see

`internal/visibility` asks the hub which agents the caller behind the request may read, before a single memory is fetched. An agent outside that set is answered with **the same empty list an agent with nothing stored gets** — and mem0 is never asked about it. An error would say *there is something here*, which is more than a caller who cannot see it should be told. The invocation route goes further: a run whose agent is not readable comes back with the same `source` a readable empty run would produce, because a different source would say the run exists and is somebody else's.

Visibility is about the grant, not about existence: the hub's plugin-context route answers "may this caller read this name" without checking the name still resolves. Where a route needs the name to still be an agent — the memories page's picker, and `/api/memories` behind it — it asks the hub's agent list as well, and an id that is readable but absent is answered as the unknown agent it is. A read of that list the hub will not answer is not evidence the agent is gone: the route fails as a hub failure — `502 hub unavailable`, or the hub's own 401/403 passed through — and `/summaries` propagates the same error, never an empty list.

`/api/personas/{id}/summary` depends on this in a visible way. AInsel has no persona→agents route, so the plugin lists agents (`GET /api/v1/agents`, `agents:read`) and filters on each one's `persona.id`. It answers the panel's question from a route that exists, at the cost of one distinction: **a persona with no agents and a persona that does not exist both read as an empty list.**

## When a view cannot answer

A view that cannot answer says so in a Notice rather than throwing — a throw lands in the console's error boundary and takes the whole page with it. The status is the plugin's, chosen for what the page can say about it:

| Situation | Answer |
| --- | --- |
| no credential on the request | `401 missing credential` |
| no `agent` on `/api/memories`, or a bad `limit` / `since` | `400` |
| the hub has no such invocation | `404 no such invocation` |
| mem0 refused or never answered | `502 mem0 unreachable` |
| the hub was reached and would not answer | `502` |
| `MEM0_URL` unset | `503 mem0 is not configured` |
| no `HUB_URL`, so nobody can say what is readable | `503 hub not configured` |
| nobody to answer "what may this caller see" | `503 visibility unavailable` — never a default yes |
| no activity volume mounted | `503 activity log unavailable` |
| a setup route, caller not a user's admin | `403 admin only` |
| a setup route, no hub | `503 hub not configured` |
| apply of a blocked plan | `400` with the plan's blocking lines |
| repair or remove of an agent this plugin never wired | `404 no install for this agent` |
| run now while dreaming is off | `409 dreaming is off` |
| run now for an agent with no dreamer | `404 the agent has no dreamer` |
| turning dreaming on, or saving a key, with no plugin encryption key | `409 dreaming key not configured` |

An empty list and a failure are never the same answer: the first means *this agent remembers nothing*, the second means *the memories are not there to read*. Conflating them is how a page teaches an operator to distrust it.

## What a dream run changed

`GET /api/invocations/{id}/changes` answers `{"changes": [...]}` from the plugin's change log: one row per edit, with `tool` (`update_memory`, `merge_memories`, `delete_memories`), `memoryId`, `before`, `after`, `reason`, `target` and `dreamer`. A row is returned only if the caller may read its **target** agent, checked with the same visibility rule as the activity route; a run with nothing readable is an empty list, and the route does not ask the hub about the run. The invocation panel shows a **Dream changes** section when the list is not empty: *Merged*, *Sharpened* and *Forgotten*, each entry with its reason and an expandable before and after. A merge's survivor shows the new text; an absorbed or forgotten memory shows "(removed)". If this route fails, the panel simply omits the section.

## What a run's memory calls are read from

`/api/invocations/{id}/activity` reads the plugin's own log first. Only when the log has nothing does it read the run's transcript (`observability:read`) and reconstruct the memory calls from it, stamping the reply `source: "transcript"`; the panel labels those rows *from transcript*.

That fallback exists for one case: a run made before this plugin, through an old hand-registered `mem0` MCP server, wrote no rows here, and an empty panel for it would read as "this run remembered nothing". The log wins wherever both exist — it is what the plugin saw — and reading both on every run would double the hub reads for the runs the plugin watched itself.

The log is SQLite on the PVC (1Gi by default), one row per call, holding a bounded 500-rune slice of the query or content and never the credential that authorised the call. It is not authoritative: lose the volume and the memories are untouched — only the history of using them is gone.
