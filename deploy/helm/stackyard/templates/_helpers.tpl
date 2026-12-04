{{/* Image reference: a digest wins over a tag. */}}
{{- define "stackyard.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default (printf "v%s" .Chart.AppVersion) }}
{{- end -}}
{{- end }}

{{/* preview.ingressAnnotationValues ({key: [value, ...]}) as newline-separated key=value lines. */}}
{{- define "stackyard.previewPins" -}}
{{- $pins := list -}}
{{- range $k, $vs := . }}{{ range $vs }}{{ $pins = append $pins (printf "%s=%s" $k .) }}{{ end }}{{ end -}}
{{- join "\n" $pins -}}
{{- end }}

{{- define "stackyard.labels" -}}
app.kubernetes.io/name: stackyard
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}
