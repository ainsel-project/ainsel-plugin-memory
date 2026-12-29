{{/*
Plugin id, the value of the manifest's `id` at the repo root. It is hardcoded
here because Helm cannot read ainsel-plugin.json; rename it together with the
manifest when copying this template. It is both the Plugin resource's name and
the label AInsel keys a plugin's objects by.
*/}}
{{- define "memory.pluginId" -}}
memory
{{- end -}}

{{/*
Chart name, overridable for the rare case of two installs of one chart.
*/}}
{{- define "memory.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully qualified release-scoped name for the objects that are not the Plugin
resource (which must be named exactly the plugin id).
*/}}
{{- define "memory.fullname" -}}
{{- $name := include "memory.name" . -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
Name of the PersistentVolumeClaim the plugin's store lives on.
*/}}
{{- define "memory.pvcName" -}}
{{ printf "%s-data" (include "memory.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end -}}

{{/*
Name the mem0 subchart gives its objects. It replicates the standard Helm
fullname logic for a dependency named mem0 -- fullnameOverride, else
release-name plus chart name -- because the subchart's Service name is only
known after the subchart renders, and $MEM0_URL has to name it. The mirror
workflow asserts the pinned subchart's fullname helper honours
fullnameOverride the same way; if it ever stops doing so, the pin does not
ship.
*/}}
{{- define "memory.mem0.fullname" -}}
{{- if .Values.mem0.fullnameOverride -}}
{{- .Values.mem0.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default "mem0" .Values.mem0.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The in-cluster address of the bundled mem0, rendered as $MEM0_URL when
mem0.enabled is true. Its port is mem0.service.port -- the mem0's own port,
not this chart's service.port, which the plugin's container, Service and
NetworkPolicy render from. The two are deliberately independent.
*/}}
{{- define "memory.mem0.url" -}}
{{- printf "http://%s.%s.svc:%v" (include "memory.mem0.fullname" .) .Release.Namespace .Values.mem0.service.port -}}
{{- end -}}

{{/*
The Secret holding the mem0 admin token. An explicit mem0.apiKeySecret.name
always wins; with the bundled server and no name, it is the conventional
<mem0 fullname>-api-key that mem0-secret.yaml creates and the subchart reads
ADMIN_API_KEY from -- both sides compute it here, so they cannot drift.
*/}}
{{- define "memory.mem0.secretName" -}}
{{- if .Values.mem0.apiKeySecret.name -}}
{{- .Values.mem0.apiKeySecret.name -}}
{{- else -}}
{{- printf "%s-api-key" (include "memory.mem0.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/*
Common labels. `ainsel.dev/plugin` is what identifies the objects as belonging
to this plugin, the rest are the Kubernetes recommended labels.
*/}}
{{- define "memory.labels" -}}
app.kubernetes.io/name: {{ include "memory.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: plugin
app.kubernetes.io/part-of: ainsel
app.kubernetes.io/managed-by: {{ .Release.Service }}
ainsel.dev/plugin: {{ include "memory.pluginId" . }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
{{- end -}}

{{/*
Selector labels. Kept free of the chart version so an upgrade never changes
a selector, and used both by the Deployment and by the NetworkPolicy, which has
to keep selecting the pods after a version bump. The label AInsel selects plugin
pods by is deliberately not here -- see memory.podLabels.
*/}}
{{- define "memory.selectorLabels" -}}
app.kubernetes.io/name: {{ include "memory.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
ainsel.dev/plugin: {{ include "memory.pluginId" . }}
{{- end -}}

{{/*
Labels for the pods themselves: the common labels plus ainsel.io/plugin, which is
what marks a pod as a plugin for AInsel. AInsel's own NetworkPolicy selects on it
and admits the hub and the event-gateway operator to the service
port, so a pod without the label gets no traffic at all. It is a pod label only:
a selector cannot change once the Deployment exists.
*/}}
{{- define "memory.podLabels" -}}
{{ include "memory.labels" . }}
ainsel.io/plugin: "true"
{{- end -}}
