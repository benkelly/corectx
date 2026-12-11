{{- define "corectx.labels" -}}
app.kubernetes.io/name: corectx
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{- define "corectx.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{- /* Environment shared by the agent and the MCP server. */}}
{{- define "corectx.liveBucket" -}}
{{- if ne (empty .Values.live.bucket) (empty .Values.live.s3.existingSecret) -}}
{{- fail "set live.bucket and live.s3.existingSecret together, or neither" -}}
{{- end -}}
{{- if and .Values.live.allowCore (not .Values.live.bucket) -}}
{{- fail "live.allowCore needs live.bucket, so that the controller deletes each core after live.keepCores" -}}
{{- end -}}
{{- /* keepCoresFloor 360 */ -}}
{{- $floor := 360 -}}
{{- $base := mustToDate "2006-01-02T15:04:05Z" "2000-01-01T00:00:00Z" -}}
{{- $secs := sub (unixEpoch (dateModify (toString .Values.live.keepCores) $base)) (unixEpoch $base) -}}
{{- if lt $secs $floor -}}
{{- fail (printf "live.keepCores %v is shorter than %ds, the longest Job deadline plus the shortest prune gap" .Values.live.keepCores $floor) -}}
{{- end -}}
{{- .Values.live.bucket -}}
{{- end -}}

{{- define "corectx.env" -}}
- name: S3_ENDPOINT
  value: {{ required "s3.endpoint is required" .Values.s3.endpoint | quote }}
- name: S3_BUCKET
  value: {{ .Values.s3.bucket | quote }}
- name: S3_SECURE
  value: {{ .Values.s3.secure | quote }}
- name: S3_ACCESS_KEY
  valueFrom:
    secretKeyRef: {name: {{ required "s3.existingSecret is required" .Values.s3.existingSecret }}, key: access-key}
- name: S3_SECRET_KEY
  valueFrom:
    secretKeyRef: {name: {{ .Values.s3.existingSecret }}, key: secret-key}
- name: CORECTX_LOG_FORMAT
  value: {{ .Values.logFormat | quote }}
{{- with .Values.otel.endpoint }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ . | quote }}
{{- end }}
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end }}
