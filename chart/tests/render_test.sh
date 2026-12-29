#!/usr/bin/env bash
# Render tests for the memory Helm chart.
#
# The chart has one rule that a plain `helm lint` cannot check: it must refuse
# to render at all without image.digest, because AInsel's Plugin resource pins
# the image by digest and a rendering with an empty digest would install a
# plugin that resolves to no image (or to a mutable tag). These tests pin that,
# the objects the chart is made of, the names that have to agree across them,
# the labels and peers AInsel's own platform NetworkPolicy needs to reach a
# plugin pod, the rule that .Values.service.port is the only place a port comes
# from, the two addresses the plugin needs to work at all (the hub's and mem0's,
# external or bundled), the bundled mem0: its refusal combinations, its
# in-cluster address, its digest-pinned images and its generated admin-token
# Secret, and the install store: the claim, the mount it is mounted at and the
# $DATA_DIR that points at it.
#
# The default (mem0.enabled=false) render is the backward-compatibility
# contract: every existing check here runs in that mode, and the bundled checks
# never replace one of them.
#
# Usage: bash chart/tests/render_test.sh
set -euo pipefail

CHART_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# A real-length digest: AInsel verifies it against the registry, a short stub
# like sha256:abc would let a truncated digest slip through.
DIGEST="sha256:7f3c1a9e4b2d856f0a1c3e5d7b9f13579ace02468bdf13579ace02468bdf1357"
REPOSITORY="ghcr.io/ainsel-project/ainsel-plugin-memory"
# A mem0 address long enough to be a real one. Required by the template, so every
# render but the ones that check that refusal have to pass it.
MEM0_URL="http://mem0.data.svc.cluster.local:8888"
# The digests a bundled install pins every subchart container to; the chart
# refuses to render a bundled install without them, so the bundled renders
# below pass them.
BUNDLED_IMAGE_DIGEST="sha256:0b1c2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f90"
BUNDLED_MCP_DIGEST="sha256:1c2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f90a1"
BUNDLED_QDRANT_DIGEST="sha256:2d3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2"
BUNDLED_OLLAMA_DIGEST="sha256:3e4f5061728394a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3"

if ! command -v helm >/dev/null 2>&1; then
  echo "FAIL helm is required to render the chart" >&2
  exit 1
fi

pass() { printf 'PASS %s\n' "$1"; }
fail() {
  printf 'FAIL %s\n' "$1" >&2
  exit 1
}

# The mem0 subchart must be resolved before anything renders, bundled or not:
# helm refuses to load a chart whose declared dependency is missing, even when
# its condition is false. It comes from the OCI mirror of the upstream chart
# (.github/workflows/mirror-mem0.yml); a fresh checkout has no charts/.
#
# The mirror is bootstrapped by hand the first time (the workflow can only be
# dispatched from main, and main only carries it after this chart has merged),
# so the mirror may not exist yet when these tests run. If resolution fails
# specifically because the pinned chart is not in the registry, the tests
# render against a local stub instead: every check below asserts this chart's
# own templates -- the addresses, refusals, Secret and labels it computes --
# and none of them reads the subchart's templates. The subchart's contract is
# asserted by the mirror workflow before it publishes. The stub renders
# nothing, is removed again on exit -- and its removal is asserted there, so a
# stub can neither survive into a package nor silently replace the real
# dependency without the run saying so. On CI (CI=true) the stub additionally
# needs an explicit ALLOW_MEM0_STUB=1: a green suite that rendered against a
# stub says nothing about the real subchart, so CI fails loudly on a missing
# mirror unless a maintainer accepts the stub verdict.
CHART_OCI_HINT="oci://ghcr.io/ainsel-project/charts"
STUB_SUBCHART=""
# mem0_pin reads the pinned mem0 dependency version from Chart.yaml. It parses
# the dependency entry itself instead of matching "version:" anywhere after
# "- name: mem0": after a field reorder in the dependency block, the grep-style
# extraction hands the stub an empty or wrong version, and the stub then stops
# matching the pin the mirror workflow checks against.
mem0_pin() {
  python3 - "$CHART_DIR/Chart.yaml" << 'PY'
import sys, yaml
d = yaml.safe_load(open(sys.argv[1])) or {}
for dep in d.get("dependencies") or []:
    if dep.get("name") == "mem0":
        print(dep["version"])
        break
PY
}
# python3 with PyYAML is present on the CI runner but not guaranteed on every
# dev machine; the fallback stays inside the mem0 dependency entry -- the
# failure mode of the previous extraction was matching a version: outside it --
# and stops at the next dependency or dedent.
mem0_pin_fallback() {
  awk '
    /^dependencies:/ { deps = 1; next }
    deps && /^[^[:space:]#-]/ { exit }
    deps && /^[[:space:]]*-[[:space:]]*name:[[:space:]]*mem0[[:space:]]*$/ { inmem = 1; next }
    inmem && /^[[:space:]]*-[[:space:]]/ { exit }
    inmem && /^[[:space:]]*version:/ { gsub(/["'"'"']/, "", $2); print $2; exit }
  ' "$CHART_DIR/Chart.yaml"
}
stub_subchart() {
  local pin
  pin="$(mem0_pin 2>/dev/null)" || true
  [ -n "$pin" ] || pin="$(mem0_pin_fallback)" || true
  [ -n "$pin" ] || fail "cannot read the mem0 dependency version from Chart.yaml"
  mkdir -p "$CHART_DIR/charts/mem0/templates"
  printf 'apiVersion: v2\nname: mem0\nversion: %s\ndescription: bootstrap stub, renders nothing; not the mirrored mem0 chart\n' "$pin" \
    > "$CHART_DIR/charts/mem0/Chart.yaml"
  STUB_SUBCHART="$CHART_DIR/charts/mem0"
  # Never leave the stub behind: a stub surviving into helm package would ship
  # as the bundled dependency, which is exactly the silent divergence the
  # no-vendoring rule in .gitignore exists to prevent. The removal is asserted
  # on the same exit -- belt-and-braces over the trap.
  trap 'rm -rf "${STUB_SUBCHART:-}"; rc=$?; if [ -n "${STUB_SUBCHART:-}" ] && [ -e "${STUB_SUBCHART}" ]; then echo "FAIL the stub subchart survived at ${STUB_SUBCHART}" >&2; exit 1; fi; exit "$rc"' EXIT
  {
    echo "WARN the pinned mem0 subchart is not in $CHART_OCI_HINT yet."
    echo "WARN Rendering against a local stub: the checks below cover this chart's own"
    echo "WARN templates only. Publish the mirror (.github/workflows/mirror-mem0.yml)"
    echo "WARN to render and test against the real subchart."
  } >&2
}
if ! ls "$CHART_DIR"/charts/mem0-*.tgz >/dev/null 2>&1 && [ ! -d "$CHART_DIR/charts/mem0" ]; then
  if [ -f "$CHART_DIR/Chart.lock" ]; then
    resolve_out="$(helm dependency build "$CHART_DIR" 2>&1)" || resolve_rc=$?
  else
    resolve_out="$(helm dependency update "$CHART_DIR" 2>&1)" || resolve_rc=$?
  fi
  if [ "${resolve_rc:-0}" -ne 0 ]; then
    case "$resolve_out" in
    *"response status code 404"* | *"404 Not Found"* | *"manifest unknown"* | *"response status code 403"* | *"403 Forbidden"*)
      # The pinned chart is not in the registry: exactly the bootstrap case the
      # stub exists for. Anything else -- an auth misconfiguration (a bare
      # "denied"), a transient upstream 404 on a different path, a malformed
      # repository -- must fail the run, not quietly downgrade the suite to
      # stub mode on CI.
      if [ "${CI:-}" = "true" ] && [ "${ALLOW_MEM0_STUB:-}" != "1" ]; then
        printf '%s\n' "$resolve_out" >&2
        fail "the pinned mem0 chart is not in $CHART_OCI_HINT. Publish the mirror (.github/workflows/mirror-mem0.yml); set ALLOW_MEM0_STUB=1 only to accept a stub-only render run on CI"
      fi
      stub_subchart
      ;;
    *)
      printf '%s\n' "$resolve_out" >&2
      fail "helm dependency resolution failed: is the pinned mem0 chart in $CHART_OCI_HINT?"
      ;;
    esac
  fi
fi

# render renders the chart with the digest and a mem0 address set; extra arguments
# (values flags, --set/--show-only) are passed through, so a later --set wins.
render() {
  helm template t "$CHART_DIR" --set "image.digest=${DIGEST}" --set "mem0.url=${MEM0_URL}" "$@"
}

# render_bundled renders the chart with the bundled mem0 on: no mem0.url (the
# both-set combination is itself refused), and every subchart container
# digest-pinned, which is what a real bundled values file carries.
render_bundled() {
  helm template t "$CHART_DIR" --namespace t-ns \
    --set "image.digest=${DIGEST}" \
    --set "mem0.enabled=true" \
    --set "mem0.image.digest=${BUNDLED_IMAGE_DIGEST}" \
    --set "mem0.mcp.image.digest=${BUNDLED_MCP_DIGEST}" \
    --set "mem0.qdrant.image.digest=${BUNDLED_QDRANT_DIGEST}" \
    --set "mem0.ollama.image.digest=${BUNDLED_OLLAMA_DIGEST}" \
    "$@"
}

# without_dreaming_key drops the dreaming-key Secret document from a render on
# stdin, so the mem0 Secret checks keep asserting only the mem0 Secrets.
without_dreaming_key() {
  awk 'BEGIN { RS = "\n---\n"; ORS = "\n---\n" } !/-dreaming-key\n/ || !/kind: Secret/ { print }'
}

# --- (a) no digest: the render must fail loudly ------------------------------

if out="$(helm template t "$CHART_DIR" 2>&1)"; then
  fail "helm template without image.digest succeeded, expected it to fail"
fi
case "$out" in
*"image.digest is required"*) pass "render without image.digest fails with 'image.digest is required'" ;;
*) fail "helm template without image.digest failed for another reason: $out" ;;
esac

# --- (a2) no mem0 address: the render must refuse -----------------------------
#
# The hub is optional (a plugin can run standalone); mem0 is not. A memory plugin
# with no memory server renders as a healthy install whose every call fails, which
# is the worse failure.

if out="$(helm template t "$CHART_DIR" --set "image.digest=${DIGEST}" 2>&1)"; then
  fail "helm template without mem0.url succeeded, expected it to fail"
fi
case "$out" in
*"mem0.url is required"*) pass "render without mem0.url fails with 'mem0.url is required'" ;;
*) fail "helm template without mem0.url failed for another reason: $out" ;;
esac

# --- (a3) bundled and external at once: the render must refuse ----------------
#
# "url is ignored when enabled" would let an operator who sets both believe they
# are pointed at their external mem0 while the pod talks to the bundled one. The
# chart refuses instead, the same way it refuses an empty digest.

if out="$(helm template t "$CHART_DIR" --set "image.digest=${DIGEST}" --set "mem0.enabled=true" --set "mem0.url=${MEM0_URL}" 2>&1)"; then
  fail "helm template with mem0.enabled and mem0.url both set succeeded, expected it to fail"
fi
case "$out" in
*"mem0.url is ignored when mem0.enabled is true"*)
  pass "render with mem0.enabled and mem0.url both set fails with 'mem0.url is ignored when mem0.enabled is true'" ;;
*) fail "render with both set failed for another reason: $out" ;;
esac

# --- (a4) a bundled render with an unpinned subchart image must refuse -------

for missing in mem0.image.digest mem0.mcp.image.digest mem0.qdrant.image.digest mem0.ollama.image.digest; do
  if out="$(helm template t "$CHART_DIR" --set "image.digest=${DIGEST}" --set "mem0.enabled=true" \
      --set "mem0.image.digest=${BUNDLED_IMAGE_DIGEST}" \
      --set "mem0.mcp.image.digest=${BUNDLED_MCP_DIGEST}" \
      --set "mem0.qdrant.image.digest=${BUNDLED_QDRANT_DIGEST}" \
      --set "mem0.ollama.image.digest=${BUNDLED_OLLAMA_DIGEST}" \
      --set "${missing}=" 2>&1)"; then
    fail "helm template with ${missing} empty succeeded, expected it to fail"
  fi
  case "$out" in
  *"${missing} is required"*) pass "render with empty ${missing} fails with '${missing} is required'" ;;
  *) fail "render with empty ${missing} failed for another reason: $out" ;;
  esac
done

# --- (b) with a digest: every object renders as AInsel expects ---------------

out="$(render)"

for want in \
  'kind: Deployment' \
  'kind: Service' \
  'kind: NetworkPolicy' \
  'kind: Plugin' \
  'apiVersion: ainsel.dev/v1alpha1' \
  'name: memory' \
  "digest: ${DIGEST}" \
  'ainsel.dev/plugin: memory' \
  'path: /healthz' \
  'runAsNonRoot: true' \
  'runAsUser: 65532' \
  'runAsGroup: 65532' \
  'readOnlyRootFilesystem: true' \
  'allowPrivilegeEscalation: false' \
  'seccompProfile:' \
  'type: RuntimeDefault' \
  '- ALL' \
  'name: http' \
  'containerPort: 8080' \
  'value: "8080"' \
  'mountPath: /etc/ainsel/plugin-key' \
  'secretName: ainsel-plugin-memory-key' \
  'optional: true'; do
  grep -qF -- "$want" <<<"$out" || fail "render output is missing '${want}'"
  pass "render output contains '${want}'"
done

# The image is pinned by digest, never by a mutable tag.
grep -Eq -- "^[[:space:]]*image: \"?${REPOSITORY}@${DIGEST}\"?$" <<<"$out" ||
  fail "render output does not pin the image to ${REPOSITORY}@${DIGEST}"
pass "render output pins the image to '${REPOSITORY}@${DIGEST}'"

# --- pod template labels -----------------------------------------------------
#
# AInsel's platform NetworkPolicy selects plugin pods by ainsel.io/plugin: "true"
# and admits the hub and the event-gateway operator to them; a pod without the
# label is selected by nothing and gets no traffic at all. It belongs on the pod
# template only: spec.selector.matchLabels is immutable once set, so a label that
# is not part of the identity of the Deployment must never enter it.

deployment="$(render --show-only templates/deployment.yaml || true)"
pod_labels="$(awk '
  /^  template:/ { tpl = 1 }
  tpl && /^    metadata:/ { meta = 1; next }
  meta && /^    spec:/ { exit }
  meta { print }
' <<<"$deployment")"
grep -qE -- 'ainsel\.io/plugin:[[:space:]]*"true"' <<<"$pod_labels" ||
  fail "pod template is not labelled ainsel.io/plugin: \"true\": $pod_labels"
pass "pod template carries the ainsel.io/plugin \"true\" label"

selector_labels="$(awk '
  /^  selector:/ { sel = 1; next }
  sel && /^  template:/ { exit }
  sel { print }
' <<<"$deployment")"
if grep -qF 'ainsel.io/plugin' <<<"$selector_labels"; then
  fail "deployment selector contains ainsel.io/plugin, selectors must stay immutable: $selector_labels"
fi
pass "deployment selector keeps ainsel.io/plugin out (it is not a selector label)"

# The plugin calls the hub with the credential the hub forwarded; the hub's
# address is a value, never a literal in the binary. An empty hub.url leaves the
# env empty, which the binary reads as "hub calls disabled".
grep -qE -- '^[[:space:]]*- name: HUB_URL$' <<<"$deployment" ||
  fail "container has no HUB_URL env: $deployment"
pass "container gets a HUB_URL env"
grep -qF 'value: "http://hub:8080"' <<<"$deployment" ||
  fail "HUB_URL does not default to the hub Service in AInsel's namespace: $deployment"
pass "HUB_URL defaults to http://hub:8080"
grep -qF 'value: "http://hub.example.test:9091"' <(render --set 'hub.url=http://hub.example.test:9091' --show-only templates/deployment.yaml) ||
  fail "hub.url does not override HUB_URL"
pass "hub.url overrides HUB_URL"

# mem0 is the memory server this plugin is the window into. Like the hub's address it
# is a value and never a literal in the image, so an install pointed at another mem0
# sets it and the pod follows.
grep -qE -- '^[[:space:]]*- name: MEM0_URL$' <<<"$deployment" ||
  fail "container has no MEM0_URL env: $deployment"
pass "container gets a MEM0_URL env"
grep -qF "value: \"${MEM0_URL}\"" <<<"$deployment" ||
  fail "MEM0_URL does not carry the rendered mem0.url: $deployment"
pass "MEM0_URL carries mem0.url"
grep -qF 'value: "http://mem0.example.test:9999"' <(render --set 'mem0.url=http://mem0.example.test:9999' --show-only templates/deployment.yaml) ||
  fail "mem0.url does not override MEM0_URL"
pass "mem0.url overrides MEM0_URL"

# The admin token comes from a Secret, and by default there is none: a mem0 server
# started with an empty ADMIN_API_KEY accepts no token, and rendering a reference to a
# Secret that does not exist would leave the pod stuck at CreateContainerConfigError.
if grep -qE -- '^[[:space:]]*- name: MEM0_API_KEY$' <<<"$deployment"; then
  fail "container gets a MEM0_API_KEY with no mem0.apiKeySecret.name set: $deployment"
fi
pass "no MEM0_API_KEY is rendered without a secret name"

secret_render="$(render --set 'mem0.apiKeySecret.name=mem0-key' --show-only templates/deployment.yaml)"
grep -qE -- '^[[:space:]]*- name: MEM0_API_KEY$' <<<"$secret_render" ||
  fail "mem0.apiKeySecret.name does not render a MEM0_API_KEY env: $secret_render"
pass "mem0.apiKeySecret.name renders a MEM0_API_KEY env"
grep -qE -- '^[[:space:]]*secretKeyRef:$' <<<"$secret_render" ||
  fail "MEM0_API_KEY is not read from a Secret: $secret_render"
pass "MEM0_API_KEY is read from a Secret, not a value"
grep -qE -- '^[[:space:]]*name: "mem0-key"$' <<<"$secret_render" ||
  fail "the secretKeyRef does not name mem0-key: $secret_render"
pass "the secretKeyRef names the Secret mem0.apiKeySecret.name gives"
grep -qE -- '^[[:space:]]*key: "api-key"$' <<<"$secret_render" ||
  fail "the secretKeyRef does not use the default key: $secret_render"
pass "the secretKeyRef uses key 'api-key' by default"
grep -qE -- '^[[:space:]]*key: "admin-key"$' <(render --set 'mem0.apiKeySecret.name=mem0-key' --set 'mem0.apiKeySecret.key=admin-key' --show-only templates/deployment.yaml) ||
  fail "mem0.apiKeySecret.key does not reach the secretKeyRef"
pass "mem0.apiKeySecret.key reaches the secretKeyRef"

# --- the plugin's store --------------------------------------------------------
#
# The pod's root filesystem is read only, so the one place the plugin may write is the
# volume below. $DATA_DIR and the mountPath are the same directory read two ways --
# the binary looks where the volume is mounted -- so a render that moved one without
# the other would have the plugin write next to its data, not into it.

# The volume is provisioned owned by root and the container is the distroless nonroot
# uid; without fsGroup the first write to it is a permission error.
grep -qE -- '^[[:space:]]*fsGroup: 65532$' <<<"$deployment" ||
  fail "the pod sets no fsGroup, so the data volume is not writable by the container: $deployment"
pass "the pod sets fsGroup 65532 so the container can write the data volume"

# One writer on the ReadWriteOnce data volume: a rolling update would start the new
# pod (and its dream driver) while the old one still holds the volume and the queue.
strategy="$(awk '
  /^spec:$/ { in_spec = 1; next }
  in_spec && /^  strategy:$/ { in_strategy = 1; next }
  in_strategy && /^    type:/ { print $2; exit }
  in_strategy && /^  [^ ]/ { exit }
' <<<"$deployment")"
[[ "$strategy" == "Recreate" ]] ||
  fail "the Deployment strategy is \"$strategy\", want Recreate (one writer on the RWO volume): $deployment"
pass "the Deployment uses the Recreate strategy, one writer on the RWO volume"

grep -qE -- '^[[:space:]]*- name: DATA_DIR$' <<<"$deployment" ||
  fail "container has no DATA_DIR env: $deployment"
pass "container gets a DATA_DIR env"
grep -qE -- '^[[:space:]]*value: /data$' <<<"$deployment" ||
  fail "DATA_DIR does not point at /data: $deployment"
pass "DATA_DIR points at /data"
mount_path="$(awk '
  /volumeMounts:/ { vm = 1; next }
  vm && /^ +securityContext:/ { exit }
  vm && /mountPath:/ { print $2; exit }
' <<<"$deployment")"
[ "$mount_path" = "/data" ] ||
  fail "the data volume is mounted at '${mount_path}', where DATA_DIR says /data"
pass "the data volume is mounted where DATA_DIR points"

pvc="$(render --show-only templates/pvc.yaml || true)"
grep -qF 'kind: PersistentVolumeClaim' <<<"$pvc" ||
  fail "the chart renders no PersistentVolumeClaim for the store: $pvc"
pass "the chart renders a PersistentVolumeClaim for the store"
grep -qE -- '^[[:space:]]*storage: "1Gi"$' <<<"$pvc" ||
  fail "the claim does not ask for 1Gi by default: $pvc"
pass "the claim asks for 1Gi by default"
grep -qE -- '^[[:space:]]*- ReadWriteOnce$' <<<"$pvc" ||
  fail "the claim is not asked for ReadWriteOnce: $pvc"
pass "the claim is asked for ReadWriteOnce"
# An empty storageClass names no class: rendering it would ask the cluster for a
# StorageClass that does not exist instead of using its default.
if grep -q 'storageClassName' <<<"$pvc"; then
  fail "the claim renders an empty storageClassName: $pvc"
fi
pass "the claim omits an empty storageClass"
grep -qF 'storageClassName: "fast-ssd"' <(render --set 'persistence.storageClass=fast-ssd' --show-only templates/pvc.yaml) ||
  fail "persistence.storageClass does not reach the claim"
pass "persistence.storageClass reaches the claim"

# The Deployment must mount the claim it renders, not a name that drifted from it.
claim_name="$(awk '/^metadata:/{meta=1; next} meta && /^  name: /{print $2; exit}' <<<"$pvc")"
[ -n "$claim_name" ] || fail "could not read the claim name from the render"
claim_ref="$(awk '
  /persistentVolumeClaim:/ { pvc = 1; next }
  pvc && /claimName:/ { print $2; exit }
' <<<"$deployment")"
[ "$claim_ref" = "$claim_name" ] ||
  fail "the Deployment mounts claim '${claim_ref}', the rendered claim is named '${claim_name}'"
pass "the Deployment mounts the claim the chart renders ('${claim_name}')"

# With persistence switched off the claim goes away, and the mount stays: the
# binary always has its $DATA_DIR, it just may not survive a restart.
if grep -q 'kind: PersistentVolumeClaim' <(render --set persistence.enabled=false); then
  fail "persistence.enabled=false still renders the PersistentVolumeClaim"
fi
pass "persistence.enabled=false omits the PersistentVolumeClaim"
if ! grep -qE -- '^[[:space:]]*- name: data$' <(render --set persistence.enabled=false --show-only templates/deployment.yaml); then
  fail "persistence.enabled=false drops the data mount"
fi
pass "persistence.enabled=false keeps /data as an emptyDir"

# The Plugin CR is what AInsel proxies to, so its spec.service.name must be the
# name the Service actually gets -- a rename in either template breaks routing.
# `|| true` keeps a broken template in the failure message rather than exiting
# silently on the first bad render.
service_render="$(render --show-only templates/service.yaml || true)"
service_name="$(awk '/^metadata:/{meta=1; next} meta && /^  name: /{print $2; exit}' <<<"$service_render")"
[ -n "$service_name" ] || fail "could not read the Service name from the render"
service_port="$(awk '/^  ports:/{ports=1; next} ports && /^ +port: /{print $2; exit}' <<<"$service_render")"
[ -n "$service_port" ] || fail "could not read the Service port from the render"

plugin="$(render --show-only templates/plugin.yaml || true)"
plugin_service_name="$(awk '/^  service:/{svc=1; next} svc && /^    name: /{print $2; exit}' <<<"$plugin")"
[ "$plugin_service_name" = "$service_name" ] ||
  fail "Plugin CR references service name '${plugin_service_name}', the Service is named '${service_name}'"
pass "Plugin CR references the rendered Service name '${service_name}'"

plugin_service_port="$(awk '/^  service:/{svc=1; next} svc && /^    port: /{print $2; exit}' <<<"$plugin")"
[ "$plugin_service_port" = "$service_port" ] ||
  fail "Plugin CR references service port '${plugin_service_port}', the Service listens on '${service_port}'"
pass "Plugin CR references the rendered Service port '${service_port}'"

# approvedPermissions is optional on the CR: an empty list must be left out
# rather than rendered as an empty one.
if grep -q 'approvedPermissions' <<<"$plugin"; then
  fail "Plugin CR renders approvedPermissions when the list is empty"
fi
pass "Plugin CR omits empty approvedPermissions"

# The list shape matters: --set with braces is helm's *map* literal syntax and
# renders `approvedPermissions:\n  invocations: read`, which the CR's []string
# field rejects. Index the list the way a real values file delivers it, and
# assert the sequence entry, so a template edit that drops list handling cannot
# stay green.
grep -qE '^[[:space:]]*- invocations:read$' <(render --set 'plugin.approvedPermissions[0]=invocations:read') ||
  fail "Plugin CR does not render approvedPermissions as a list entry"
pass "Plugin CR renders approvedPermissions as a list entry"

# groupAccess is optional the same way: it names the groups whose background
# identity the plugin may act for, and an empty list is not a grant of nothing.
if grep -q 'groupAccess' <<<"$plugin"; then
  fail "Plugin CR renders groupAccess when the list is empty"
fi
pass "Plugin CR omits empty groupAccess"

grep -qE '^[[:space:]]*- sre$' <(render --set 'plugin.groupAccess[0]=sre') ||
  fail "Plugin CR does not render groupAccess as a list entry"
pass "Plugin CR renders groupAccess as a list entry"

# Optional objects stay optional: switching them off removes them entirely.
if grep -q 'kind: Plugin' <(render --set plugin.create=false); then
  fail "plugin.create=false still renders the Plugin resource"
fi
pass "plugin.create=false omits the Plugin resource"

if grep -q 'kind: NetworkPolicy' <(render --set networkPolicy.enabled=false); then
  fail "networkPolicy.enabled=false still renders the NetworkPolicy"
fi
pass "networkPolicy.enabled=false omits the NetworkPolicy"

# The NetworkPolicy must admit exactly the two platform clients that reach a
# plugin pod -- the hub proxy and the event-source-gateway operator -- each as
# its own podSelector peer, and nothing else, on the service port. A single
# merged peer would AND the two label sets and admit neither.
np="$(render --show-only templates/networkpolicy.yaml || true)"
for peer in 'app.kubernetes.io/component: hub' 'app.kubernetes.io/component: event-gateway-operator'; do
  grep -qF -- "$peer" <<<"$np" ||
    fail "NetworkPolicy does not allow the '${peer}' pod selector"
  pass "NetworkPolicy allows ingress from '${peer}'"
done
peers="$(grep -c -- '- podSelector:' <<<"$np" || true)"
[ "$peers" = "2" ] ||
  fail "NetworkPolicy renders ${peers} podSelector peers, expected the hub and the operator as two of them"
pass "NetworkPolicy renders the two peers as separate podSelector entries"
grep -qE -- "port: ${service_port}" <<<"$np" ||
  fail "NetworkPolicy does not restrict ingress to the service port"
pass "NetworkPolicy restricts ingress to the service port ${service_port}"

# --- (c) service.port is the only place the port comes from ------------------
#
# The container port, the $PORT the binary reads, the Service and the
# NetworkPolicy must all follow .Values.service.port. A chart that hardcoded the
# container port while the Service and the NetworkPolicy moved would send DNAT'd
# traffic to a port nothing listens on: the plugin would serve nothing while
# every object rendered happily. That makes it a test, not a comment.

moved="$(render --set service.port=9090 --show-only templates/deployment.yaml || true)"
grep -qF 'containerPort: 9090' <<<"$moved" ||
  fail "service.port=9090 does not move containerPort: $moved"
pass "service.port=9090 moves containerPort to 9090"
grep -qF 'value: "9090"' <<<"$moved" ||
  fail "service.port=9090 does not move the PORT env: $moved"
pass "service.port=9090 moves the PORT env to \"9090\""
# Checked per form rather than as a bare '8080': the HUB_URL default legitimately
# carries the hub's own port, which is the hub's Service port and not this
# container's. What must never appear is a copy of service.port, in any of the
# three shapes the container can take it.
for hard in 'containerPort: 8080' 'port: 8080' 'value: "8080"'; do
  if grep -qF -- "$hard" <<<"$moved"; then
    fail "service.port=9090 still leaves a hardcoded '${hard}' in the Deployment: $moved"
  fi
done
pass "service.port=9090 leaves no hardcoded 8080 in the Deployment"

svc_moved="$(render --set service.port=9090 --show-only templates/service.yaml || true)"
grep -qE -- '^[[:space:]]+port: 9090$' <<<"$svc_moved" ||
  fail "service.port=9090 does not move the Service port: $svc_moved"
pass "service.port=9090 moves the Service port to 9090"

np_moved="$(render --set service.port=9090 --show-only templates/networkpolicy.yaml || true)"
grep -qE -- '^[[:space:]]+port: 9090$' <<<"$np_moved" ||
  fail "service.port=9090 does not move the NetworkPolicy port: $np_moved"
pass "service.port=9090 moves the NetworkPolicy port to 9090"

# --- (c2) an empty allowFrom would be allow-all: the render must refuse it ---

for bad in 'networkPolicy.allowFrom=null' 'networkPolicy.allowFrom[0]=null'; do
  if out="$(render --set "$bad" 2>&1)"; then
    fail "render with $bad succeeded, expected it to fail"
  fi
  case "$out" in
  *"networkPolicy.allowFrom"*) pass "render with $bad fails instead of allowing every source" ;;
  *) fail "render with $bad failed for another reason: $out" ;;
  esac
done

# --- (e) the bundled mem0 ------------------------------------------------------
#
# With mem0.enabled the chart brings the server itself up and points the plugin
# at it. The plugin's own objects must all still render -- bundling is additive.

bundled="$(render_bundled)"

bundled_deployment="$(render_bundled --show-only templates/deployment.yaml)"
grep -qE -- '^[[:space:]]*- name: MEM0_URL$' <<<"$bundled_deployment" ||
  fail "bundled container has no MEM0_URL env: $bundled_deployment"
# The address is the subchart's own Service, computed by memory.mem0.url: the
# standard fullname of a dependency named mem0 under release t, in the release
# namespace, on mem0.service.port.
grep -qF 'value: "http://t-mem0.t-ns.svc:8888"' <<<"$bundled_deployment" ||
  fail "bundled MEM0_URL does not point at the in-cluster mem0 Service: $bundled_deployment"
pass "bundled MEM0_URL points at the in-cluster mem0 Service"

# mem0.service.port is the mem0's port and moves MEM0_URL...
moved_mem0="$(render_bundled --set mem0.service.port=9999 --show-only templates/deployment.yaml)"
grep -qF 'value: "http://t-mem0.t-ns.svc:9999"' <<<"$moved_mem0" ||
  fail "mem0.service.port=9999 does not move MEM0_URL: $moved_mem0"
pass "mem0.service.port=9999 moves MEM0_URL to 9999"
# ...and this chart's service.port is the plugin's and must not. The chart owns
# one port and mem0 owns its own; conflating them would send the hub to a port
# nothing serves, or the plugin to a mem0 that is not there.
moved_plugin="$(render_bundled --set service.port=9090 --show-only templates/deployment.yaml)"
grep -qF 'value: "http://t-mem0.t-ns.svc:8888"' <<<"$moved_plugin" ||
  fail "service.port=9090 moved MEM0_URL, which is mem0's own port: $moved_plugin"
grep -qF 'containerPort: 9090' <<<"$moved_plugin" ||
  fail "service.port=9090 did not move the plugin's containerPort: $moved_plugin"
pass "service.port=9090 moves the plugin's port and leaves MEM0_URL alone"

# A fullnameOverride moves the subchart's Service name, and MEM0_URL with it:
# the two are computed by the same rule on both sides of the dependency edge.
moved_name="$(render_bundled --set mem0.fullnameOverride=mem0-shared --show-only templates/deployment.yaml)"
grep -qF 'value: "http://mem0-shared.t-ns.svc:8888"' <<<"$moved_name" ||
  fail "mem0.fullnameOverride does not move MEM0_URL: $moved_name"
pass "mem0.fullnameOverride moves MEM0_URL with the subchart's Service"

# Every image a bundled install starts is pinned by digest -- no tag-form image
# may survive into a bundled render, the plugin's own included. This is the
# rule that keeps the mem0 chart's appVersion latest out of a plugin default.
tag_form="$(grep -E '^[[:space:]]*image: ' <<<"$bundled" | grep -v '@sha256:' || true)"
if [ -n "$tag_form" ]; then
  fail "bundled render contains tag-form images: $tag_form"
fi
pass "bundled render pins every image by digest (no tag-form image: lines)"

# The admin-token Secret: rendered once, named by convention, and referenced by
# the plugin. The mem0 server reads the same conventional name (the mirror
# workflow asserts the pinned subchart consumes ADMIN_API_KEY from it).
grep -qE -- '^[[:space:]]*kind: Secret$' <<<"$bundled" ||
  fail "bundled render creates no admin-token Secret"
secrets="$(grep -cE -- '^[[:space:]]*kind: Secret$' <<<"$(without_dreaming_key <<<"$bundled")" || true)"
[ "$secrets" = "1" ] ||
  fail "bundled render creates ${secrets} Secrets, expected exactly the one admin-token Secret"
pass "bundled render creates exactly one admin-token Secret"
grep -qE -- '^[[:space:]]*name: t-mem0-api-key$' <<<"$bundled" ||
  fail "the admin-token Secret is not named t-mem0-api-key (memory.mem0.secretName's convention)"
pass "the admin-token Secret carries the conventional name"
grep -qE -- '^[[:space:]]*name: "t-mem0-api-key"$' <<<"$bundled_deployment" ||
  fail "the plugin's MEM0_API_KEY does not reference the generated Secret: $bundled_deployment"
pass "the plugin's MEM0_API_KEY references the generated Secret"

# A generated token must be valid base64 of 32 characters -- the Secret renders
# under data, so the value is the encoded form.
token="$(grep -E '^  "api-key": ' <<<"$bundled" | head -1 | sed 's/^  "api-key": "\(.*\)"$/\1/')"
[ -n "$token" ] || fail "could not read the generated token from the Secret"
if ! decoded="$(printf '%s' "$token" | base64 -d 2>/dev/null)" || [ "${#decoded}" -ne 32 ]; then
  fail "the generated token is not 32 characters of valid base64: '$token'"
fi
pass "the generated token is 32 characters, base64-encoded in the Secret"

# Bringing your own Secret removes the generated one and points both sides at
# the named Secret (the name passes into the subchart with the rest of the
# mem0 block).
byo="$(render_bundled --set mem0.apiKeySecret.name=my-mem0-token)"
if grep -qE -- '^[[:space:]]*kind: Secret$' <<<"$(without_dreaming_key <<<"$byo")"; then
  fail "mem0.apiKeySecret.name set, the chart still generates a Secret"
fi
pass "mem0.apiKeySecret.name suppresses the generated Secret"
grep -qE -- '^[[:space:]]*name: "my-mem0-token"$' <(render_bundled --set mem0.apiKeySecret.name=my-mem0-token --show-only templates/deployment.yaml) ||
  fail "MEM0_API_KEY does not name the Secret the operator gave"
pass "MEM0_API_KEY names the Secret the operator gave"

# The bundled path never needs mem0.url, and the external path never renders
# the bundled objects: switching modes must not leave the other one's debris.
if grep -qE -- '^[[:space:]]*kind: Secret$' <<<"$(render | without_dreaming_key)"; then
  fail "external render (mem0.enabled=false) generates a mem0 admin-token Secret"
fi
pass "external render generates no mem0 Secret"

# --- (e) the dreaming key -----------------------------------------------------

# The plugin seals the dreaming provider's API key with a key from a Secret the
# chart makes. The default render creates it (kept on uninstall, so sealed rows
# stay readable) and the env points at it; naming your own removes it.
dk="$(render --show-only templates/dreaming-key.yaml)"
grep -qE -- '^[[:space:]]*kind: Secret$' <<<"$dk" || fail "default render has no dreaming-key Secret"
grep -qE -- '^[[:space:]]*name: t-memory-dreaming-key$' <<<"$dk" || fail "dreaming-key Secret is not named <fullname>-dreaming-key: $dk"
grep -qE -- 'helm.sh/resource-policy: keep' <<<"$dk" || fail "dreaming-key Secret lacks the keep annotation"
dkval="$(grep -E '^[[:space:]]*key: ' <<<"$dk" | head -1 | sed 's/^[[:space:]]*key: "\{0,1\}\([^"]*\)"\{0,1\}$/\1/')"
if [ "$(printf '%s' "$dkval" | base64 -d 2>/dev/null | wc -c | tr -d ' ')" -ne 32 ]; then
  fail "dreaming key is not base64 of 32 bytes: '$dkval'"
fi
pass "default render makes a kept dreaming-key Secret holding base64 of 32 bytes"

dep="$(render --show-only templates/deployment.yaml)"
grep -A8 -E -- 'name: DREAMING_KEY$' <<<"$dep" | grep -qE -- 'name: "?t-memory-dreaming-key"?$' ||
  fail "DREAMING_KEY does not reference t-memory-dreaming-key: $dep"
grep -A8 -E -- 'name: DREAMING_KEY$' <<<"$dep" | grep -qE -- 'key: "?key"?$' || fail "DREAMING_KEY does not read key 'key'"
grep -A8 -E -- 'name: DREAMING_KEY$' <<<"$dep" | grep -qE -- 'optional: true$' || fail "DREAMING_KEY secretKeyRef is not optional"
pass "DREAMING_KEY reads key 'key' of the generated Secret, optionally"

if grep -qE -- '^[[:space:]]*kind: Secret$' <<<"$(render --set dreaming.keySecret=mine)"; then
  fail "dreaming.keySecret set, the chart still renders a Secret"
fi
grep -A8 -E -- 'name: DREAMING_KEY$' <<<"$(render --set dreaming.keySecret=mine --show-only templates/deployment.yaml)" |
  grep -qE -- 'name: "?mine"?$' || fail "DREAMING_KEY does not name the Secret the operator gave"
pass "dreaming.keySecret suppresses the Secret and names the operator's"

# --- (d) the chart lints -----------------------------------------------------

# Lint the chart as it is installed, in both modes: an external mem0 with
# mem0.url set, and a bundled one with the subchart digests. A lint of a render
# no install ever makes checks nothing.
if ! lint_out="$(helm lint "$CHART_DIR" --set "image.digest=${DIGEST}" --set "mem0.url=http://mem0:8000" 2>&1)"; then
  fail "helm lint failed (external mem0): ${lint_out}"
fi
pass "helm lint passes with image.digest and mem0.url set (external mem0)"

if ! lint_out="$(render_bundled >/dev/null 2>&1 && helm lint "$CHART_DIR" --set "image.digest=${DIGEST}" \
    --set "mem0.enabled=true" \
    --set "mem0.image.digest=${BUNDLED_IMAGE_DIGEST}" \
    --set "mem0.mcp.image.digest=${BUNDLED_MCP_DIGEST}" \
    --set "mem0.qdrant.image.digest=${BUNDLED_QDRANT_DIGEST}" \
    --set "mem0.ollama.image.digest=${BUNDLED_OLLAMA_DIGEST}" 2>&1)"; then
  fail "helm lint failed (bundled mem0): ${lint_out}"
fi
pass "helm lint passes with mem0.enabled=true and the subchart digests (bundled mem0)"

printf '\nAll chart render checks passed.\n'
