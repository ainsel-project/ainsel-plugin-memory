# Running mem0 for the plugin

The plugin does not store memories itself. It is the door, and a mem0 REST
server is the shelf. The chart runs only the plugin: mem0 is its own
deployment, which you install first and then point the plugin at with
`mem0.url`. This page walks through that, in order.

## 1. Deploy a mem0 REST server

Any mem0 that serves the REST API the plugin calls will do. These are the
routes:

| Route | Used for |
|---|---|
| `POST /memories` | `add_memory` |
| `POST /search` | `search_memories`, the operator search |
| `GET /memories?user_id=…` | `list_memories`, the Memories view, the dreamer's reads |
| `GET /entities` | aggregate per-agent memory counts for the Memories picker |
| `GET /memories/{id}` | reading one memory before a change |
| `PUT /memories/{id}` | `update_memory`, `merge_memories` |
| `DELETE /memories/{id}` | `delete_memories` |

mem0's own self-hosted REST server (the `server/` app in the mem0 repository)
provides them; check that the version you run serves `PUT /memories/{id}`,
which older servers lack. Run it with a vector store (Qdrant) behind it, in its
own namespace or release.

`GET /entities` must also be available: `/summaries` uses its aggregate
`total_memories` counts to order and disable the Memories picker's agents. The
route returns counts, not memory bodies. Mem0 currently scans at most 10,000
vector rows and includes expired memories in those counts.

Two settings on the server side are worth getting right before the first memory
is written:

- **The embedder.** Memories written with one embedder cannot be read back
  with another. The plugin was developed against `BAAI/bge-small-en-v1.5`
  (384 dimensions), because mem0's default OpenAI embedder did not work for
  this setup. Pick one and keep it: changing it later means a fresh
  collection, not an upgrade.
- **The extraction model.** Every agent `add_memory` waits on mem0's LLM
  extraction, inside the plugin's 60 s MCP request timeout. Use a fast,
  non-reasoning ("flash") model. A heavyweight reasoner overruns the budget on
  realistic content, and every agent write then times out (`-32001`).

Check the server answers before going on:

```bash
curl -s -o /dev/null -w '%{http_code}\n' \
  "http://<mem0-service>.<namespace>.svc:<port>/memories?user_id=probe"
# 200
```

A 500 here usually means the vector store is unreachable or its collection
does not match the embedder.

## 2. Decide on the admin token

If your mem0 server is set up with an admin token (`ADMIN_API_KEY`), it
accepts only requests that carry it as `Authorization: Bearer …`. A server
without one accepts every request, and the plugin needs no token.

- **With a token** (anything beyond a private dev cluster): put the token in
  a Secret in the plugin's namespace, under the key `api-key`, and give the
  server the same value as `ADMIN_API_KEY`:

  ```bash
  kubectl -n <ainsel-namespace> create secret generic mem0-api-key \
    --from-literal=api-key="$(openssl rand -base64 24)"
  ```

  The plugin reads it with `mem0.apiKeySecret.name=mem0-api-key`. The token is
  never a chart value: a token in a values file is a token in a Git repo.
- **Without a token**: leave `mem0.apiKeySecret.name` empty, and the plugin
  sends no `Authorization` header.

This token reads and writes every agent's memories, and the plugin is the
only component that should hold it (see [threat-model.md](threat-model.md)).

## 3. Let the plugin reach mem0

The chart's NetworkPolicy covers only ingress to the plugin. If the namespace
mem0 runs in denies ingress by default, allow the plugin's pods in:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: mem0-allow-memory-plugin
  namespace: <mem0-namespace>
spec:
  # Only the mem0 server: an empty selector would open every pod in the
  # namespace to the plugin. Use the labels your mem0 Deployment sets.
  podSelector:
    matchLabels:
      app.kubernetes.io/name: mem0
  policyTypes: [Ingress]
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: <ainsel-namespace>
          podSelector:
            matchLabels:
              ainsel.dev/plugin: memory
      ports:
        - port: <mem0-port>
```

If the AInsel namespace restricts egress, the plugin's pods need the matching
egress rule too. A plugin that cannot reach mem0 still goes Ready, and then
answers every memory call with "mem0 unreachable". A blocked connection is a
policy question before it is a plugin question.

## 4. Install the plugin against it

```bash
helm install memory oci://ghcr.io/ainsel-project/charts/memory \
  --version <version> \
  --set image.digest=sha256:… \
  --set mem0.url=http://<mem0-service>.<namespace>.svc:<port> \
  --set mem0.apiKeySecret.name=mem0-api-key   # only with a token
```

`mem0.url` is required: the chart refuses to render without it, because a
memory plugin with no memory server would look healthy and fail every call.

## 5. Check it end to end

1. `kubectl get plugin memory` reads `Ready`.
2. The plugin's Setup page in the console lists the agents it can wire. Wire
   one, or turn on memory for all agents.
3. Run that agent once. Its `add_memory` and `search_memories` calls show on
   the run's invocation panel, and the memory appears on the Memories page
   under the agent's name.

If the calls show `mem0 unreachable`, go back to step 3. If they show
`mem0 returned 401`, check that the Secret's token and the server's
`ADMIN_API_KEY` match. If `update_memory` answers `mem0 returned 404` or `405`,
the server does not serve `PUT /memories/{id}`: upgrade it.

## Why the chart does not bundle mem0

Earlier versions of the chart had a `mem0.enabled` switch, meant to install
mem0 as a Helm subchart mirrored into GHCR. The mirror was never published,
and the subchart it pinned never met what the chart expected from it: an
admin token read from a Secret, and its own naming rules. So the switch never
worked, and it is gone. Running mem0 as its own release also keeps its
lifetime separate from the plugin's: `helm uninstall memory` cannot delete
the memories.
