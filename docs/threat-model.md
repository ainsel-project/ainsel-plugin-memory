# Threat model

What this plugin holds, who may reach it, and where each guarantee is enforced.
Read [agent-tools.md](agent-tools.md) for the tool-level rules this document
assumes; this one answers the different question: *what does an attacker gain,
and who stops it.*

**Status.** This is a self-assessment, not the result of a security review. A
focused review of caller resolution and the audience split in
`internal/mcp/server.go` and the console API auth path is planned before the
repo goes public; its findings are the natural first revision of this file.
Nothing here should be read as "reviewed".

## Assets, in the order they hurt to lose

| Asset | Where it lives | What it is |
|---|---|---|
| Agents' stored memories | the mem0 server (external, or Qdrant on its PVC when bundled) | every `add_memory` an agent ever made, per `user_id` — the actual sensitive content |
| The mem0 admin token | the plugin's pod env (`$MEM0_API_KEY`, from a Secret) | one credential that reads and writes **every** agent's memories. The plugin is the only component that holds it — that is the concentrated risk of this design |
| Memory content, second copy | the plugin's activity log (SQLite on its PVC) | a 500-rune slice of every query and stored content, plus the full before-text of every dream change (`dream_changes`) |
| The dreaming provider API key | the plugin's settings table, sealed with the plugin's 32-byte key (`<fullname>-dreaming-key`) | spend authority on an LLM provider; write-only through the UI |
| The plugin's hub credential | the pod identity the hub mints | the background loop's power to write images, agents and triggers in its `groupAccess` groups |
| Installer trust in signed artifacts | cosign signatures from `release.yml@refs/tags/v.*` | the signing identity is the workflow *ref*: moving signing to another file silently breaks every installer's trust config |

Two facts about memory content follow from the table. It exists in **two
stores**: deleting from mem0 does not delete from the activity log. And on a
bundled install the memories live on **Qdrant's claim**, not the plugin's —
`helm uninstall` deletes it too, unless the StorageClass retains; a reinstall
starts with an empty register. That is a data-retention fact, not an uninstall
footnote.

## Trust boundaries

```
agent runtime ──(hub-minted credential)──▶ /mcp            ← caller resolution decides identity
console/user  ──(hub proxy, admin flag)──▶ /api/...         ← permission + visibility checks
plugin        ──(mem0 admin token)──────▶ mem0             ← the only hop with cross-agent power
plugin        ──(plugin identity)───────▶ hub API          ← loop writes, group-gated
GitHub CI     ──(actions on floating tags today)─▶ GHCR artifacts ← supply chain for what installers run; pinning: #39
```

Every boundary crossing that carries identity is resolved by the hub, not by
argument parsing — see the next section for what that buys and what it costs.

## Who can read which agent's memories

| Caller | Reads | Enforced by |
|---|---|---|
| An agent (its own credential) | only its own `user_id` — the id comes from the hub-minted credential (`agent:<id>`), never from an argument; no agent tool takes one | caller resolution in `internal/caller` + the tool handlers |
| A bound dreamer | exactly its one target: reads, plus bounded writes (update / merge / forget) | the binding table, re-read on **every** call; foreign memory ids are refused before the first write |
| An operator | only agents the hub's visibility check returns; an out-of-scope agent comes back as **no results**, not a refusal — a refusal would confirm the agent exists | the hub, queried in chunks of ≤500 names before mem0 is ever asked |
| A caller with no credential | nothing — but sees the full tool list | handlers, not the listing; `missing caller`. "Listed but unusable" is deliberate: the listing costs nothing when identity is checked at use |
| **The plugin itself** | **everything**, via the mem0 admin token | nothing in this plugin — this is the concentrated risk; compromise of the plugin pod is compromise of all memories |

The isolation invariant, stated plainly: *an agent is its id, and its id is its
credential.* No path from tool arguments to another agent's `user_id` exists
for agent callers; the one legitimate cross-agent path is the dreamer binding,
and it is the plugin's own table, not user input.

## Threats, and who owns each mitigation

| Threat | Who stops it |
|---|---|
| Agent A reads or writes agent B's memory via tool arguments | The plugin: agent id from credential only; agent tools take no `agent` argument; dream tools read the target from the binding, never from input |
| A dreamer runs wild on its target | The plugin owns the whole bounded-write design: forget cap `max(1, total/20)` per target per rolling 24h, 30-day recall protection, merge ≤10 memories, reason required, full before-text kept in `dream_changes` — every change recoverable by reading |
| An operator browses agents outside their visibility | The hub answers the visibility check; the plugin asks before mem0 and never names out-of-scope agents at all (reads return as empty) |
| An unauthenticated pod calls `/mcp` or `/api` directly | The chart's NetworkPolicy admits only the hub and the event-gateway; a pod that reached the plugin around the hub would face `missing caller` on MCP anyway — but it is not supposed to get there |
| Stored provider key leaked from a database dump | Sealed with the plugin's own key before it is stored; the page never returns it (write-only; it shows only whether one is set). Losing the key leaves stored keys unreadable, not leaked |
| A memory-content read that should be invisible succeeds | Out-of-scope operator reads answer "no results" — the deliberate information-disclosure choice, so existence and ownership stay private |
| CI publishes a signed-but-attacker-built image | `release.yml` runs only on `v*` tags, and its signing identity is exactly what installers match on. Action pinning is not in place yet — see *Mitigations not yet in place* |
| A dependency with a known reachable CVE ships | No gate runs today — see *Mitigations not yet in place* |

## Mitigations not yet in place

A threat model is only worth reading if it states what is *actually* enforced.
These controls are tracked in issue #39 and were not yet merged when this was
written; when one lands, move it into the table above and drop it here.

- **Workflow actions float on major tags** (`actions/checkout@v5`,
  `sigstore/cosign-installer@v3`, …), and two workflows publish with
  `packages: write`: `release.yml` (the plugin image and chart) and
  `mirror-mem0.yml` (the bundled mem0 chart). `ci.yml` and
  `release-please.yml` hold no `packages` permission and push nothing. Until
  every action is pinned to a full commit SHA (with a Dependabot config to move
  the pins), a retagged action in either of those two is a path to publishing an
  attacker-built artifact under a legitimate signature.
- **No `govulncheck` gate.** A Go dependency with a known *reachable*
  vulnerability ships silently today.

## Explicitly out of scope

- **mem0's own hardening.** The mem0 server (and Qdrant/Ollama when bundled)
  is an external trust: the plugin authenticates to it with the admin token and
  assumes the server is yours. A compromised mem0 is out of this plugin's
  reach — and note that *it does not need the plugin at all* to read
  everything.
- **The hub's authentication.** Caller identity is whatever the hub's
  credential minting says it is. `internal/caller` trusts that minting; a hub
  bug that mints the wrong subject is a hub bug, named here as external trust.
- **Memory poisoning by the agent's own writes.** An agent writing false or
  adversarial memories about itself is a trusted-input question the plugin
  does not police: it has the credential for exactly that `user_id`. There is
  no cross-agent path for poisoned content to travel.
- **Denial of service** against mem0, Ollama or the plugin (including the
  1000-memory dream read cap, which bounds a dream's work, not an attack).
- **The activity log's retention.** The log holds memory-content slices by
  design (the console's invocation view needs them). Truncating or
  encrypting it is an operator decision the plugin does not make.

## Pointers

- Identity rules and failure answers: [agent-tools.md](agent-tools.md)
- Bounded-write details: [README — Dreaming](../README.md#dreaming)
- Uninstall and retention: [README — Uninstalling](../README.md#uninstalling)
