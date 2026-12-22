{{- define "pgtool.fullname" -}}
{{- if contains "pgtool" .Release.Name -}}
{{- .Release.Name | trunc 53 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-pgtool" (.Release.Name | trunc 46 | trimSuffix "-") -}}
{{- end -}}
{{- end -}}

{{- define "pgtool.selector" -}}
app.kubernetes.io/name: pgtool
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "pgtool.labels" -}}
{{ include "pgtool.selector" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}
