{{- define "apam.name" -}}{{ .Chart.Name }}{{- end -}}
{{- define "apam.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}{{ .Release.Name | trunc 63 | trimSuffix "-" }}{{- else -}}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}{{- end -}}
{{- end -}}
{{- define "apam.labels" -}}
app.kubernetes.io/name: {{ include "apam.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}
{{- define "apam.selector" -}}
app.kubernetes.io/name: {{ include "apam.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
{{- define "apam.secret" -}}{{ .Values.webhook.existingSecret | default (include "apam.fullname" .) }}{{- end -}}
