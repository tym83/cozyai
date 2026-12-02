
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
