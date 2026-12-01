{{- define "cozyai.labels" -}}
app.kubernetes.io/part-of: cozyai
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "cozyai.componentLabels" -}}
{{ include "cozyai.labels" .root }}
app.kubernetes.io/name: cozyai-{{ .name }}
app.kubernetes.io/component: {{ .name }}
{{- end -}}

{{/* cozyai.image renders repository:tag[@digest] with the optional mirror prefix. */}}
{{- define "cozyai.image" -}}
{{- $img := .image -}}
{{- $tag := $img.tag | default .root.Chart.AppVersion -}}
{{- if and $img.digest (not (regexMatch "^sha256:[a-f0-9]{64}$" $img.digest)) -}}{{ fail "image digest must be sha256:<64 hex>" }}{{- end -}}
{{- $repo := $img.repository -}}
{{- with .root.Values.global.imageRegistry -}}{{- $repo = printf "%s/%s" (trimSuffix "/" .) $repo -}}{{- end -}}
{{- printf "%s:%s" $repo $tag -}}{{- with $img.digest -}}@{{ . }}{{- end -}}
{{- end -}}
