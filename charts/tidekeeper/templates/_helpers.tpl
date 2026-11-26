{{- define "tidekeeper.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "tidekeeper.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "tidekeeper.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "tidekeeper.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "tidekeeper.selectorLabels" -}}
app.kubernetes.io/name: {{ include "tidekeeper.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "tidekeeper.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "tidekeeper.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "tidekeeper.webhookServiceName" -}}
{{- printf "%s-webhook" (include "tidekeeper.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "tidekeeper.webhookSecretName" -}}
{{- printf "%s-webhook-tls" (include "tidekeeper.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Chart-generated webhook certificate. The Secret is looked up first so that a
`helm upgrade` keeps the existing CA instead of rotating it on every render.
Returns a dict with ca, crt and key (base64 encoded).
*/}}
{{- define "tidekeeper.webhookCert" -}}
{{- $secret := lookup "v1" "Secret" .Release.Namespace (include "tidekeeper.webhookSecretName" .) -}}
{{- if and $secret $secret.data (index $secret.data "ca.crt") -}}
{{- dict "ca" (index $secret.data "ca.crt") "crt" (index $secret.data "tls.crt") "key" (index $secret.data "tls.key") | toJson -}}
{{- else -}}
{{- $svc := include "tidekeeper.webhookServiceName" . -}}
{{- $cn := printf "%s.%s.svc" $svc .Release.Namespace -}}
{{- $ca := genCA (printf "%s-ca" (include "tidekeeper.fullname" .)) (int .Values.webhook.certValidityDays) -}}
{{- $cert := genSignedCert $cn nil (list $svc (printf "%s.%s" $svc .Release.Namespace) $cn) (int .Values.webhook.certValidityDays) $ca -}}
{{- dict "ca" ($ca.Cert | b64enc) "crt" ($cert.Cert | b64enc) "key" ($cert.Key | b64enc) | toJson -}}
{{- end -}}
{{- end -}}
