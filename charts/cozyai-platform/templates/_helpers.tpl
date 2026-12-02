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

{{- define "cozyai.corporateEnv" -}}
{{- range $name, $value := dict "HTTP_PROXY" .Values.hardening.httpProxy "HTTPS_PROXY" .Values.hardening.httpsProxy "NO_PROXY" .Values.hardening.noProxy "http_proxy" .Values.hardening.httpProxy "https_proxy" .Values.hardening.httpsProxy "no_proxy" .Values.hardening.noProxy }}
- name: {{ $name }}
  value: {{ $value | quote }}
{{- end }}
{{- if .Values.hardening.caBundleConfigMap }}
{{- range $name := list "SSL_CERT_FILE" "REQUESTS_CA_BUNDLE" "CURL_CA_BUNDLE" "NODE_EXTRA_CA_CERTS" }}
- name: {{ $name }}
  value: /etc/cozyai/corporate-ca/ca-bundle.crt
{{- end }}
{{- end }}
{{- end -}}
{{- define "cozyai.corporateMount" -}}
{{- if .Values.hardening.caBundleConfigMap }}
- name: corporate-ca
  mountPath: /etc/cozyai/corporate-ca
  readOnly: true
{{- end }}
{{- end -}}
{{- define "cozyai.corporateVolume" -}}
{{- if .Values.hardening.caBundleConfigMap }}
- name: corporate-ca
  configMap:
    name: {{ .Values.hardening.caBundleConfigMap | quote }}
    items: [{key: ca-bundle.crt, path: ca-bundle.crt}]
{{- end }}
{{- end -}}
{{- define "cozyai.ingressClass" -}}
{{- if .root.Values.hardening.privateOnly -}}
{{- required "privateOnly requires hardening.internalIngressClass" .root.Values.hardening.internalIngressClass -}}
{{- else -}}{{ .class }}{{- end -}}
{{- end -}}
