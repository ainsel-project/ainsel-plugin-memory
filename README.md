# AInsel Memory Plugin

Gives AInsel agents a memory of their own — and gives operators a way to look into it. Agents get `add_memory`, `search_memories` and `list_memories` plus a skill, registered for them by AInsel and scoped to the calling agent; every call is logged. An agent bound as a dreamer also gets five dream tools for the one agent it dreams for. Operators browse and search memories per agent, see what a run searched for and stored next to its transcript, and see memory use across the agents using a persona — read-only. An admin wires agents up with the Setup wizard at `/p/memory/setup`: it attaches the plugin's MCP server to an agent's image and grants the plugin's skill to the agent, and a background loop keeps that wiring in place.

Reads and writes the self-hosted [mem0](https://github.com/mem0ai/mem0) REST server. Nothing here stores a memory of its own: the plugin is the door and the log, mem0 is the shelf.

**Scope.** Each agent's memory is its own: the mem0 `user_id` is the agent's AInsel resource id (`metadata.name`, like `a-5950e4c3`), taken from the credential the hub minted and never from an argument. Normal agents only add memories. A dreamer — an agent bound to exactly one other agent — may also update, merge and forget that one agent's memories, because a memory that repeats, contradicts or has gone vague is better fixed where it lives than worked around on every search. Those changes stay bounded: a memory recalled in the last 30 days cannot be forgotten, forgetting is capped at a twentieth of the target's memories per day, and every change keeps the old text and the reason in the plugin's change log, so nothing a dreamer does is unrecoverable by hand. Operators still get no write at all. The limits are spelled out in [docs/agent-tools.md](docs/agent-tools.md#the-dream-tools).

## What the two audiences get

| | Agents | Operators |
|---|---|---|
| Reached through | AInsel's agent MCP endpoint | AInsel's own MCP server, and the console |
| Tools | `add_memory`, `search_memories`, `list_memories` — always their own memory; a bound dreamer also has the five dream tools, for its one target only | `memory_search_agent_memories`, `memory_list_agent_memories`, `memory_get_memory_activity` — over the agents the caller may read; admins also get the settings and dreaming tools (`memory_get_settings`, `memory_update_settings`, `memory_get_dreaming_status`, `memory_get_dreaming_metrics`, `memory_run_dreaming`, `memory_get_eligibility`) |
| Can see another agent | never | only what AInsel's visibility says they may |
| Console | — | `/p/memory`, the admin-only `/p/memory/setup` wizard, plus the invocation and persona slots |

Tool names are registered bare; the `memory_` prefix on an operator's copy is added by the hub. See [docs/agent-tools.md](docs/agent-tools.md).

## Install

The chart owns everything the plugin needs in the cluster: the Deployment, Service, PersistentVolumeClaim, NetworkPolicy and the `ainsel.dev/v1alpha1` `Plugin` resource that registers it with the hub.

### Which versions go together

| Plugin | Hub (AInsel) | External mem0 chart | Bundled mem0 subchart | Notes |
|---|---|---|---|---|
| 0.1.x | ≥ [`530070a`](https://github.com/ainsel-project/ainsel/commit/530070a), and ≥ [`f610c3d`](https://github.com/ainsel-project/ainsel/commit/f610c3d) (`v0.3.0`) for the plugin to grant the skill | ≥ 0.2.2; `update_memory` and `merge_memories` need ≥ 0.4.0 | 0.2.2 (pinned) | A bundled install **cannot sharpen or merge**: the pinned subchart is 0.2.2 and those two calls need the mem0 chart's 0.4.0 route. Forgetting, search and the dreamer's reads work on 0.2.2. Built against plugin API 1.1 (`@ainsel/plugin-sdk` 1.1.0). |

The table is the place versions are looked up; [Upgrading](#upgrading) keeps the narrative of why the two hub commits matter. The version and digest to deploy with are printed by `release.yml`'s job summary for every release — `<version>` and the digests below are filled from there.

With `mem0.enabled=true` the chart brings the mem0 server itself up — the mem0 API, Qdrant and Ollama as a Helm subchart — and points the plugin at its in-cluster Service. One command, no mem0 to find and run elsewhere:

```bash
helm install memory oci://ghcr.io/ainsel-project/charts/memory \
  --version <version> \
  --set image.digest=sha256:… \
  --set mem0.enabled=true \
  --set mem0.image.digest=sha256:… \
  --set mem0.mcp.image.digest=sha256:… \
  --set mem0.qdrant.image.digest=sha256:… \
  --set mem0.ollama.image.digest=sha256:…
```

`image.digest` is required (the chart refuses to render without it) because AInsel pins a plugin by digest — that is what ties a running pod to a signed release. The four `mem0.*.digest` values follow the same rule: a bundled install pins every container it starts, including the subchart's, and the render refuses any that are missing. They ship as chart defaults once the subchart pin is mirrored (`.github/workflows/mirror-mem0.yml` prints the values to set); until then pass them as above.

**Where the bundled mem0 comes from.** The subchart is not a copy of some public chart: it is the maintained mem0 chart, packaged and published to `oci://ghcr.io/ainsel-project/charts/mem0` by [`.github/workflows/mirror-mem0.yml`](.github/workflows/mirror-mem0.yml), which verifies it against the render contract the parent templates rely on before pushing. A packaged install pulls it from GHCR and needs no access to anything private. To carry your own mirror, set the workflow's `FORGEJO_HOST` and `FORGEJO_PATH` repository variables and its `FORGEJO_READONLY_TOKEN` secret to your chart source; to need none of that, run an external mem0 (`mem0.enabled=false`, `mem0.url=…`) — the default shape, and the one that asks nothing of this repo.

The bundled server gets its own admin token: the chart generates a Secret on first install and reuses it on every upgrade, so a default bundled install is authenticated on both sides rather than running with an empty `ADMIN_API_KEY`. Set `mem0.apiKeySecret.name` to bring your own.

Two things a bundled install is worth knowing up front:

- **Reachability is already there.** The plugin's NetworkPolicy is ingress-only, and AInsel restricts no egress, so the plugin reaching a mem0 in the same namespace needs no extra rule — nothing to discover at the first "connection refused".
- **Node sizing.** A bundled install adds the mem0 API, Qdrant and Ollama pods, and Ollama dominates. On a small dev cluster, prefer the external option below.

To point at a mem0 you run elsewhere instead — the shape every install had before `mem0.enabled` — give its address and leave `mem0.enabled` false (the default):

```bash
helm install memory oci://ghcr.io/ainsel-project/charts/memory \
  --version <version> \
  --set image.digest=sha256:… \
  --set mem0.url=http://mem0:8888
```

`mem0.url` is required when `mem0.enabled` is false, for the same reason as the digest: a memory plugin with no memory server is an install that answers every call with "mem0 unreachable", and a pod that starts only to fail every call is worse than a render that fails. Setting both `mem0.url` and `mem0.enabled=true` is refused rather than silently ignored — an operator who sets both should not end up believing the pod talks to their external mem0 when it talks to the bundled one.

**Updating and merging need a newer mem0.** `update_memory` and `merge_memories` call mem0's `PUT /memories/{id}`, which the AInsel mem0 chart serves from 0.4.0; an external mem0 has to offer the same route. On an older server those two answer `mem0 returned 405` or `mem0 returned 404` and change nothing. Forgetting calls `DELETE /memories/{id}`, which every supported mem0 (chart 0.2.2 included) already serves. Agent memory, search, and the dreamer's reads work on any mem0 the plugin already supported.

To see it in a console before any release is signed, use AInsel's own [development loop](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md#the-development-loop) — install `./chart` with your own digest on a dev install that sets `plugins.requireSignature: false`, approve the declared permissions, and watch `kubectl get plugin memory` until the Ready column reads `Ready`. Standalone (`docker run`, no hub) answers the JSON routes but shows nothing: outside a console nothing answers `/api/v1/plugins/memory/api`, and no agent call reaches `/mcp` without the hub.

## Releasing

Releases run the same way as in [ainsel-project/ainsel](https://github.com/ainsel-project/ainsel): release-please keeps a release PR open from the conventional commits on `main` (`.github/workflows/release-please.yml`), bumping `CHANGELOG.md`, `ainsel-plugin.json` and `chart/Chart.yaml` together. Merging it creates the `vX.Y.Z` tag and starts `.github/workflows/release.yml` on that tag, which builds, signs and pushes the image and chart and prints the digest to deploy with. Publishing stays on the tag ref because that ref is the signing identity below; release-please therefore runs with the workflow token, not a PAT, so the tag is published once.

## Signing

AInsel ships `plugins.requireSignature` defaulting to **true**, and an unsigned image never goes Ready: the plugin stays `Ready=False` with reason `SignatureRejected`, and the proxy 404s a plugin that is not available. Releases of this repo are signed keyless by the release workflow (GitHub OIDC, no key to manage), so an installer trusts that identity once, in AInsel's values:

```yaml
plugins:
  signing:
    keyless:
      - issuer: https://token.actions.githubusercontent.com
        subjectRegExp: ^https://github\.com/ainsel-project/ainsel-plugin-memory/\.github/workflows/release\.yml@refs/tags/v.*$
```

To sign with your own key instead, add it under `plugins.signing.keys` and point the workflow's secret at the same key. `requireSignature: false` is a dev setting, not a fix for a signature that will not verify.

## Configuration

| Value | Meaning |
|---|---|
| `image.repository`, `image.digest` | What runs. The digest is required; a mutable tag is never deployed. |
| `mem0.enabled` | Bundle the mem0 server (subchart) instead of pointing at an external one. `false` by default, and `false` renders exactly what this chart always rendered. |
| `mem0.url` | The mem0 REST server, rendered as `$MEM0_URL`. Required when `mem0.enabled` is false; must be empty when it is true (both set is refused). |
| `mem0.apiKeySecret.name` / `.key` | A Secret holding the mem0 admin token, rendered as a `secretKeyRef` on `$MEM0_API_KEY`. For an external mem0 with no `ADMIN_API_KEY`, leave `name` empty — an unauthenticated dev server accepts no token at all. With `mem0.enabled=true` and `name` empty, the chart generates the Secret (once: an existing one is reused on upgrade, so the token does not rotate out from under the plugin pod). A token in `values.yaml` is a token in a Git repo. |
| `mem0.service.port` | The port the bundled mem0 serves (default 8888) — the mem0's own port. `service.port` is the plugin's, and moving one does not move the other. |
| `mem0.image.digest`, `mem0.mcp.image.digest`, `mem0.qdrant.image.digest`, `mem0.ollama.image.digest` | Digest pins for every container the bundled install starts. Required when `mem0.enabled=true`, same rule as the plugin image. |
| `mem0.qdrant.persistence.enabled` / `size` / `storageClass` | The vector store's volume — where the memories actually live when the server is bundled. On by default (10Gi, cluster default class). Note the lifetime: this claim is the memories, the plugin's own PVC is only the activity log, and `helm uninstall` deletes both unless the StorageClass retains. |
| `mem0.llmModel` | The extraction model every agent `add_memory` waits on. It runs inside the plugin's 60s MCP request timeout: use a fast flash model — a heavyweight reasoner blows the budget on realistic content and every agent write times out (`-32001`). Empty (the default) inherits the subchart's default deliberately; set it explicitly to own that choice. |
| `mem0.embedderModel` / `embeddingDims` | The embedder memories are written with (`BAAI/bge-small-en-v1.5` / 384; mem0's own OpenAI default is broken). Changing either invalidates the existing Qdrant collection (`ainsel_memories`) — you need a fresh collection, not an upgrade. |
| `hub.url` | Where the plugin reaches the hub (`$HUB_URL`, default `http://hub:8080`). Empty means standalone: the plugin runs, and the views that need the hub say they cannot tell what there is to see. |
| `persistence.enabled` / `size` / `storageClass` | The activity log's volume, mounted at `/data` (`$DATA_DIR`). The container's root filesystem is read-only, so this is the one place it may write. |
| `service.port` | The one port this chart owns: container port, `$PORT`, Service port and the NetworkPolicy's allowed port all render from it. |
| `networkPolicy.allowFrom` | Which pods may reach that port — by default AInsel's two: the hub and the event-gateway operator. Nothing else talks to a plugin directly; a pod that reached it around the hub would bypass the hub's authentication and permission checks. |
| `plugin.create` / `disabled` / `approvedPermissions` / `groupAccess` | The `Plugin` CR. `groupAccess` names the groups the Setup wizard and its re-apply loop may wire: the loop runs on the plugin's background identity, and a group outside this list is left alone. Empty on install — an admin grants it here, or under Plugins → Memory → Group Access, before anything can be wired. For dreaming the role has to allow writes: the dreamer agent and its trigger are created as the plugin, and the hub runs its group-write check against the plugin's principal. |

## What AInsel registers, and what the plugin creates

Nothing of the plugin's is attached by hand. From the manifest, the hub registers:

- the **`plugin-memory` MCP server row** — URL on the hub's `/api/internal/plugins/memory/agent-mcp`, `ManagedBy: plugin`. Updating or deleting it as a user comes back `409 managed by plugin memory`.
- the **`memory-usage` skill row** — the text served at `/skills/usage/SKILL.md` ([content/skills/usage/SKILL.md](content/skills/usage/SKILL.md)). Read-only the same way.

Both are attached to an agent by whoever manages agents — by hand in AInsel's UI, or by the Setup wizard, which an admin drives. They attach at different levels, and the wizard follows the hub's model: the **MCP server is an image row**, so attaching it is a full-list update of the image and it reaches every agent that runs on it; the **skill is an agent grant**, assigned to the one agent the wizard picked and to no other. The wizard only ever adds: it reads an image's full list and writes it back with the plugin's row appended, never removes a row another wiring put there, never reads or writes the image's env (where its secrets are), and never deletes an agent or an image. The same holds for the re-apply loop: it puts back what the manifest registers when it goes missing — the image's row from the image, the agent's grant from the agent — and takes nothing away. In the cluster, the chart creates the Deployment, Service, PVC and NetworkPolicy, and AInsel reconciles the `Plugin` CR into them.

What the plugin writes of its own: its activity log — one row per memory call, on the PVC — which is what the console shows next to a run; a recall row for each memory the agent's own `search_memories` handed back, tied to that search's activity row, plus the stamp of when recall tracking began (recalls before it were never recorded); and the installs table beside it, which remembers what each wiring added so a remove takes back exactly that.

## Memory for all agents

Setup has a **Memory for all agents** switch (admin only). Turned on, every agent the plugin can reach gets memory, including agents created later; the plugin wires them itself. Turned off, it stops adding agents and **removes nothing**: existing wirings, and every stored memory, stay as they are.

Setup lists the agents that are not getting memory under **Not getting memory**, each with its reason:

- `dreamer` — dreamers keep no memories; they only tidy their target's.
- `managed elsewhere` — another manager owns the agent, so the plugin does not touch it. This includes agents on hub-managed images (such as the built-in `ainsel-standard-pi`, managedBy `ainsel`): the hub refuses writes to those images, so the plugin lists their agents here and does not wire them.
- `no group access` — the agent sits in a group the plugin may not act for.
- `excluded` — an admin excluded it by hand; **Include again** brings it back.
- `no image` — the agent has no image to attach the memory server to.

The installs table and the agents picker have an **Exclude** action, so an agent can be excluded before it is wired. An excluded agent keeps its wiring, but the plugin's memory tools refuse its calls. This is enforced at the tools, not in the wiring, so it holds even where the agent shares an image with agents that do get memory. While the switch is on, **Remove** also excludes the agent: otherwise the plugin would wire it again within minutes. Setup asks before doing both. See [docs/views.md](docs/views.md#memory-for-all-agents) for the page.

## Dreaming

An agent that has used memory for a while collects repeats and vague entries. Dreaming tidies them. It is **one setting** on the **Dreaming** page (admin only, `/p/memory/dreaming`): a switch, the provider, model and API key the dreamers run on, how often a round starts (daily, every 2 days or weekly) and at what time of day. Turned on, every agent that has memory and is not excluded dreams; agents added later join at the next pass. The page also shows the queue, a Run now button and what dreaming did over the last 30 nights. It never names the machinery below: you do not pick agents, and no dreamer or trigger is shown.

**How it works underneath.** Each dreaming agent has its own **dreamer**, a second agent bound to it and created by the plugin; the binding lives in the plugin's own table. The dreamer reads its target's memories through the [dream tools](docs/agent-tools.md#the-dream-tools) and works in a fixed order: merge duplicates, resolve contradictions, sharpen vague entries, and forget last, and only memories that are wrong. It cannot touch any agent but its target; the binding is read on every call.

- **One dream at a time.** Dreamers do not run in parallel: at most one dreamer's run is started or running at any moment. The plugin's queue starts them in turn.
- **Disabled cron triggers, enabled for one dated minute.** Every dreamer has a cron trigger, and it is created and kept disabled. Only the plugin's queue enables one: it gives the trigger a schedule naming one exact minute a couple of minutes ahead (date included, so the hub's cron catch-up cannot fire it for days it missed), and disables it again once the run it caused appears. The hub process must run in UTC: the schedule names an exact UTC minute, and the hub's cron reads it on the hub's own clock. The queue starts only dreamers in groups the plugin may act for; a hub that refuses the enable outright (`400`, `403`, `404`) is recorded `failed-to-start` at once.
- **Rounds.** A round dreams every target once. It starts at the configured time on the configured frequency (`every-2-days` fires on days whose unix-day number is even; `weekly` on the chosen weekday; the default is daily at 02:00 UTC). Within a round the least recently dreamed agent goes first (an agent never dreamed counts as the oldest; ties go by agent id). If a round comes due while the previous one still has agents queued or running, the new one is skipped and logged; a per-agent Run now outside a round does not count, and the round queues behind it. **Run now** starts a round at once (when one is running, it queues only the agents not yet dreamed in it); the per-agent Run now moves that agent to the front, right after the current dream.
- **Timeouts.** A run whose invocation does not appear within 5 minutes of the enable is recorded `failed-to-start`; one that has not ended 60 minutes after it started is recorded `timed-out`, and the queue moves on. While the hub cannot list invocations the queue does not wait for ever, but it does not hand off early either: a run whose start the hub could not show may really be dreaming, so past the 5 minutes its trigger is turned off and the next dream waits until 60 minutes after the enable (then `timed-out`); one successful listing without the invocation records `failed-to-start` at once. The queue checks every 30 seconds and keeps its state in the plugin's database, so a restart resumes watching the recorded run.
- **Remove tears the dreamer down.** Removing an agent's wiring in Setup also deletes its dreamer and trigger. Excluding an agent, turning dreaming off, or an agent that stops being eligible does the same on the next pass; the memories stay.
- **The key.** The provider's API key is sealed with the plugin's encryption key (below) before it is stored, is write-only (the page shows only whether one is set) and is passed to a dreamer when it is created or re-keyed. A page banner says when the plugin has no encryption key or the stored key can no longer be read.

The limits are the plugin's, not the dreamer's prompt:

- A target loses at most `max(1, total/20)` memories to forgetting in a rolling 24 hours, counted across every dreamer of that target.
- A memory the agent recalled in the last 30 days is protected from forgetting. While recall tracking is younger than that, nothing looks unused yet, and the dream context says so.
- A merge absorbs at most ten memories into its survivor.
- Every change needs a reason, and the full before-text of every change is kept in the change log (the activity log's `dream_changes` table), so nothing a dream does is unrecoverable by reading. The invocation panel shows each run's changes as merged, sharpened and forgotten, with the before and after behind each.

**Turning it on and off.** Turning it on needs a provider, a model, a key (stored or typed in the same save) and, for `custom`, a URL; each is refused with the missing field named. The runtime image is the target's own. The dreamer agent and its cron trigger are written with the plugin's own credential, and the agent is stamped `managedBy` plugin-memory, so only the plugin can change or delete it. A `403` on either create means the plugin's `agents:write` / `triggers:write` are not approved or its group access does not allow writes. Turning dreaming off marks each dreamer first and tears down after: the dream tools refuse that dreamer immediately, and a step that fails leaves the binding at "disabling" for the next pass to finish. A plugin upgraded from per-agent dreaming adopts the dreamers it finds as the setting (on, with their provider and model, no key yet) and tears nothing down; enter the key on the page to cover agents added later.

**The background loop** (the same one that re-applies wirings) keeps dreaming whole: it creates a dreamer for each newly eligible agent, re-creates a trigger that went missing (disabled), re-grants the dreaming skill and updates a dreamer whose model or key is older than the setting. It tears a dreamer down when dreaming is off, the agent is no longer wanted, or the target is confirmed deleted, and it skips bindings in groups the plugin may no longer act for. "Confirmed" has to account for how the hub answers the plugin: deleting an agent or trigger through the hub removes its ownership row too, so the plugin's later reads of it come back `403`, not `404`. A resource therefore counts as gone on a `404`, or on a `403` when it is also absent from the plugin's own complete listing of a group the plugin may act for; a listing that stopped short, a group outside the plugin's, or any other answer counts as "cannot tell", and nothing is torn down or re-created on it.

**Requirements and limits.**

- `update_memory` and `merge_memories` need a mem0 that serves `PUT /memories/{id}`: the AInsel mem0 chart from 0.4.0. The subchart bundled here still pins 0.2.2, so a bundled install can sharpen nothing until that pin moves; `delete_memories` works on both.
- A dreamer gets no agent-level tool grant, because the hub's tool catalog cannot list a plugin's tools. This works while an empty grant allows everything. When [ainsel #368](https://github.com/ainsel-project/ainsel/issues/368) makes an empty grant deny all, the hub has to learn plugin tools first.
- A target with more than 1000 memories is dreamed partially: the tools read at most 1000.

### Dreaming key

The plugin seals the dreaming provider's API key before it stores it, with a 32-byte key from the Secret `<fullname>-dreaming-key` (`memory-dreaming-key` for `helm install memory …`) (key `key`, mounted as `$DREAMING_KEY`). The chart generates it once and keeps it on uninstall (`helm.sh/resource-policy: keep`), so an upgrade never changes it. Set `dreaming.keySecret` to use your own Secret instead (base64 of 32 bytes under `key`); the chart then renders none. Losing the key leaves stored provider keys unreadable until they are entered again.

> **Warning:** install and upgrade with `helm install`/`helm upgrade`, not `helm template | kubectl apply`. A template render cannot `lookup` the live Secret, so it carries a fresh random key and applying it replaces the stored one.

On uninstall, see [Uninstalling](#uninstalling): the dreamers and triggers are left behind.

## Uninstalling

Deleting the `Plugin` CR (or `helm uninstall memory`) removes the chart's cluster objects and, with the CR, the two plugin-authored rows: `plugin-memory` and `memory-usage`. What stays behind, on purpose:

- **mem0's memories.** Uninstalling never deletes one. The only forgetting the plugin does is a dreamer's `delete_memories`, within its limits, while it is installed. To forget an agent's memories wholesale, delete them in mem0 (its `user_id` is the agent's AInsel id). With the server bundled (`mem0.enabled=true`), they live on Qdrant's claim, not the plugin's PVC — and `helm uninstall` deletes that claim too, so a bundled install's memories do not survive an uninstall unless the StorageClass retains. A reinstall starts with an empty register, not a restored one.
- **The activity log** on the PVC (`/data`). `helm uninstall` deletes the claim it created; a retained or statically-provisioned volume keeps the rows until the volume is reclaimed.
- **Dreamers and their triggers.** The hub's uninstall deletes only the `Plugin` CR, the `plugin-memory` MCP row and the plugin's skill rows; agents and triggers made through the platform API stay in place ([writing-a-plugin.md, "Uninstalling Leaves What You Created"](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md#uninstalling-leaves-what-you-created); the hub source at origin/main has no `managedBy` cleanup on CR delete). So every dreamer agent and cron trigger stays, while its dream tools stop answering, because the plugin is gone. The triggers are disabled and fire only when the plugin enables one, so with the plugin gone they no longer fire; deleting them is still the cleanup. Turning dreaming off on the Dreaming page *before* uninstalling is the clean path. Afterwards the two are removed differently. The dream cron triggers carry no `managedBy`, so any writer of the group can delete them in the console. The dreamer agents are plugin-managed: the hub API answers `409` to an edit or delete even from an admin, so they are removed in the cluster with `kubectl delete agent <id>`. The bindings and the change log stay in the plugin's SQLite on its PVC, with the activity log.
- **The generated admin-token Secret** (bundled installs with no `mem0.apiKeySecret.name`). It goes with the release; a fresh install generates a fresh token.

A wiring made by the Setup wizard detaches itself: the installs table's Remove takes back exactly the rows that wiring added — the MCP server off the image where no other wiring of that image claims it, the skill off the agent it was granted to — leaving anything a hand-wiring or another agent's wiring put in place. What the wizard did not add stays where it is, and detaching it — like removing an old `mem0` MCP server an earlier setup registered by hand — is an edit in AInsel's own UI, not the plugin's to undo.

## Upgrading

**This plugin needs a hub at or past [`530070a`](https://github.com/ainsel-project/ainsel/commit/530070a)**, which is the commit that retired `AgentImage.spec.enabledSkills` and moved skill grants onto agents (`PUT`/`DELETE /api/v1/skills/{id}/assignments/{agentId}`). Against an older hub the assignment route is not the one this plugin calls, and against a newer one an old client's `enabledSkills` is accepted and silently ignored — the failure this change ends.

**And a hub at or past [`f610c3d`](https://github.com/ainsel-project/ainsel/commit/f610c3d)** — [ainsel#355](https://github.com/ainsel-project/ainsel/pull/355), which release `v0.3.0` carries — the change that lets a plugin holding `agents:write` make an assignment at all. The hub authorises a plugin call twice — its route table first, then the handler — and before that change the table sent every write under `/api/v1/skills` to `skills:write`, the assignment routes among them, while the handler authorises an assignment as a write on the agent. The two disagreed, the table answered first, and a plugin approved for exactly this manifest's permissions was refused before the handler ran: every grant came back `403`, and no agent ever received the skill. Against such a hub the Setup page's **Drift** column says so — `cannot grant the memory-usage skill: hub refused (403)` — instead of going on showing a correction an older build wrote.

Two consequences of that move, both worth knowing before an upgrade:

- **An image-side grant no longer reaches an agent.** An agent that held `memory-usage` only because its image listed it loses it until it is wired by the wizard (or the skill is assigned to it in AInsel's console, at Skills → `memory-usage`). There is no migration pass: the plugin only writes agents the wizard picked and has an install row for, so a fan-out to every agent on a wired image would be writing agents nobody asked it to wire. Re-running the wizard over the agents you want is the fix.
- **The install is not permission-transparent.** The manifest now declares `agents:write` (a skill grant is authorised against the agent, not the image) and `skills:read` (the plan proves the skill row exists before it promises the grant). Until an admin approves them — in AInsel's permission UI, or by listing them in the chart's `plugin.approvedPermissions` — each missing one fails differently, and both are worth recognising from the error:
  - **No `agents:write`:** every assignment comes back `403`, and the wizard reports that agent's failure. Its MCP row still lands, and the install row records the server it added while claiming no grant — so a later remove still takes that server back, and a re-apply after the permission is approved adds the skill. The row also says the grant was refused, in its **Drift** column, so the failure is on the page and not only in the pod log; the pass that succeeds clears it. The same `403` from a hub that predates `f610c3d` (`v0.3.0`) reads the same way, and the fix there is the hub, not the approval.
  - **No `skills:read`:** the wizard cannot plan at all — the preview and the apply both read the skill row before promising the grant, and a refusal to answer is not read as "the skill does not exist". Expect the wizard's plan to fail with `cannot read the memory-usage skill`, not a refused grant. The re-apply loop is not affected the same way: it skips the skill half of a pass it cannot answer and still keeps the image's rows.

## Permissions

Ten, from the closed vocabulary. Seven reads: `agents:read` (which agents there are, which use a persona, and which already hold the plugin's skill — the read the wizard plans against), `agent-images:read` (what an image already carries), `personas:read`, `skills:read` (whether the hub has the `memory-usage` row at all, so the preview never promises a grant that would 404), `invocations:read` (whose run an invocation id was), `observability:read` (the run's transcript, which is the fallback view of a run that predates this plugin), and `triggers:read` (whether a dreamer's trigger still exists). Three writes, used only behind the Setup wizard's admin gate (and by the re-apply loop, as the plugin): `agent-images:write` — attaching the plugin's MCP server to an image is a full-list update of it, made as the admin who asked — `agents:write`, which is what granting the `memory-usage` skill to an agent costs (the hub authorises a skill assignment against the agent), and `triggers:write`, which creates and removes a dreamer's nightly cron trigger. The dreamer agents and their triggers are written with the plugin's own credential, not the admin's, so the plugin's group access has to allow writes for them. `triggers:read` and `triggers:write` are new with dreaming, so an admin approves them on upgrade. Approve them at install or later in AInsel's permission UI; a new permission is an admin's step, not an automatic one. The plugin's agent writes for dreaming (creating the dreamer) use `agents:write` as well. Beyond a dreamer's own memory edits through the dream tools, there is no write to an agent's memory, its env, or anything else: the wizard's writes are the image's MCP-server list and tool catalog, and the one skill grant on the agent it wires.

## Pages and slots

`/p/memory` (the memories register, with the agent picker), `/p/memory/setup` (the admin-only wiring wizard: pick agents, preview the plan, apply, and the installs table with repair and remove), `/p/memory/dreaming` (the admin-only Dreaming page: the one dreaming setting, the queue and the metrics), and the `invocation.panel` and `persona.panel` slots on AInsel's run and persona pages. They are built from the console's own primitives and exist only inside a console — [docs/views.md](docs/views.md) says what each shows, the routes behind them, and what each failure reads as.

## Status and what is still open

Built against the platform contract as implemented (phases 1–6, plugin API 1.1) and a hub at or past `530070a`, where a skill grant is an agent's (see [Upgrading](#upgrading)) — and a hub carrying `f610c3d` (`v0.3.0`), without which the hub's route gate refuses every grant: the manifest, the scoped credential, the proxy, the hub calls, the console UI, and phase 6's tool-audience split and plugin-shipped skill. The UI is written against the published [`@ainsel/plugin-sdk`](https://www.npmjs.com/package/@ainsel/plugin-sdk) 1.1.0.

Three things the platform does not deliver yet, named rather than worked around in secret:

- **A durable run subject on invocations** (AInsel addition 2). Until then the invocation id a memory call is logged against comes only from the hub's request header / `plugin-context`, so a run's rows are the calls made through this plugin — which is why the invocation view has a transcript fallback at all.
- **The manifest package as a published Go module** ([template #7](https://github.com/ainsel-project/ainsel-plugin-template/issues/7)). `internal/manifest/` is vendored from AInsel's `shared/api/plugin`, so a rule change there is a re-vendor here.
- **No persona→agents route.** `GET /api/v1/personas/{id}` has no sub-route for it, so the persona panel reads the agent list and filters on each agent's `persona.id` ([internal/hubapi/hub.go](internal/hubapi/hub.go)). Consequence: the panel cannot tell a persona with no agents from a persona that does not exist, and answers both as an empty list.

## Links

- [docs/agent-tools.md](docs/agent-tools.md) — the agent, dream and operator tools, their arguments, limits and identity rules.
- [docs/views.md](docs/views.md) — the console's pages, slots and routes.
- [docs/threat-model.md](docs/threat-model.md) — what the plugin holds, who may reach it, and what is deliberately not protected.
- [Author guide](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md) — [the development loop](https://github.com/ainsel-project/ainsel/blob/main/docs/writing-a-plugin.md#the-development-loop), tool audiences, uninstall semantics.
- [Template](https://github.com/ainsel-project/ainsel-plugin-template) — the starting point for new AInsel plugins.
