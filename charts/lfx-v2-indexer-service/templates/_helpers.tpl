{{- /*
Copyright The Linux Foundation and each contributor to LFX.
SPDX-License-Identifier: MIT
*/ -}}

{{/*
Name for the OpenSearch index-setup Job, bounded to the Kubernetes
63-character DNS label limit. Release names up to 53 chars combined with the
"-opensearch-index-setup" suffix can otherwise exceed it.
*/}}
{{- define "lfx-v2-indexer-service.indexJobName" -}}
{{- printf "%s-opensearch-index-setup" .Release.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Parse the same integer h/m/s/ms duration forms supported by the grace check.
Keep milliseconds until the final grace rounding so sub-second waits aren't lost. */}}
{{- define "lfx-v2-indexer-service.durationMillis" -}}
{{- $value := toString .value -}}
{{- if or (eq $value "") (not (regexMatch "^([0-9]+h)?([0-9]+m)?([0-9]+s)?([0-9]+ms)?$" $value)) -}}
{{- fail (printf "%s must use integer h/m/s/ms components (e.g. 1m30s or 1500ms)" .name) -}}
{{- end -}}
{{- $ms := regexFind "[0-9]+ms" $value -}}
{{- $rest := regexReplaceAll "[0-9]+ms" $value "" -}}
{{- $hours := regexFind "[0-9]+h" $rest -}}
{{- $minutes := regexFind "[0-9]+m" $rest -}}
{{- $seconds := regexFind "[0-9]+s" $rest -}}
{{- $total := 0.0 -}}
{{- if $hours }}{{- $total = addf $total (mulf ($hours | trimSuffix "h" | float64) 3600000.0) }}{{- end -}}
{{- if $minutes }}{{- $total = addf $total (mulf ($minutes | trimSuffix "m" | float64) 60000.0) }}{{- end -}}
{{- if $seconds }}{{- $total = addf $total (mulf ($seconds | trimSuffix "s" | float64) 1000.0) }}{{- end -}}
{{- if $ms }}{{- $total = addf $total ($ms | trimSuffix "ms" | float64) }}{{- end -}}
{{- if gt $total 9223372036854.0 }}{{- fail (printf "%s exceeds Go's duration range" .name) }}{{- end -}}
{{- printf "%.0f" $total -}}
{{- end -}}

{{/* Preserve pure JSON mapping fixtures while sharing provisioning settings. */}}
{{- define "lfx-v2-indexer-service.privateIndexBody" -}}
{{- $body := fromJson .mapping -}}
{{- $_ := set $body "settings" (dict "index" (dict "number_of_shards" (.job.numberOfShards | int) "number_of_replicas" (.job.numberOfReplicas | int))) -}}
{{- toJson $body -}}
{{- end -}}

{{/*
Service account the Deployment runs as. When the chart creates one, it
defaults to the chart name, which the IRSA role in lfx-v2-opentofu trusts.
*/}}
{{- define "lfx-v2-indexer-service.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- .Values.serviceAccount.name | default .Chart.Name -}}
{{- else -}}
{{- .Values.serviceAccount.name | default "default" -}}
{{- end -}}
{{- end -}}

{{/*
Fails when more than one OpenSearch authentication mode is enabled.
*/}}
{{- define "lfx-v2-indexer-service.validateOpenSearchAuth" -}}
{{- if and .Values.opensearch.awsSigV4.enabled .Values.opensearch.auth.enabled -}}
{{- fail "opensearch.awsSigV4.enabled and opensearch.auth.enabled are mutually exclusive" -}}
{{- end -}}
{{- end -}}

{{/*
Pod spec lines for the setup Jobs: with SigV4 they run as the chart's service
account so the IRSA webhook injects the role and web identity token.
*/}}
{{- define "lfx-v2-indexer-service.jobServiceAccount" -}}
{{- if .Values.opensearch.awsSigV4.enabled }}
serviceAccountName: {{ include "lfx-v2-indexer-service.serviceAccountName" . }}
{{- end }}
{{- end -}}

{{/*
Shell for the setup Jobs that defines oscurl, a curl wrapper carrying the
configured OpenSearch authentication. With SigV4 it first exchanges the IRSA
web identity token for temporary credentials (STS AssumeRoleWithWebIdentity
takes the token itself, so the call is unsigned), keeping the keys in a curl
config file rather than on the command line.
*/}}
{{- define "lfx-v2-indexer-service.oscurl" -}}
{{- include "lfx-v2-indexer-service.validateOpenSearchAuth" . }}
{{- if .Values.opensearch.awsSigV4.enabled }}
OS_REGION="{{ .Values.opensearch.awsSigV4.region }}"
OS_REGION="${OS_REGION:-${AWS_REGION:-}}"
if [ -z "${OS_REGION}" ] || [ -z "${AWS_ROLE_ARN:-}" ] || [ -z "${AWS_WEB_IDENTITY_TOKEN_FILE:-}" ]; then
  echo 'OpenSearch SigV4 needs AWS_ROLE_ARN, AWS_WEB_IDENTITY_TOKEN_FILE and a region: check the service account IRSA annotation'
  exit 1
fi
STS_RESPONSE=$(curl -sS --fail --connect-timeout 5 --max-time 10 "https://sts.${OS_REGION}.amazonaws.com/" \
  --data-urlencode 'Action=AssumeRoleWithWebIdentity' \
  --data-urlencode 'Version=2011-06-15' \
  --data-urlencode "RoleArn=${AWS_ROLE_ARN}" \
  --data-urlencode 'RoleSessionName=lfx-v2-indexer-setup' \
  --data-urlencode "WebIdentityToken@${AWS_WEB_IDENTITY_TOKEN_FILE}")
sts_value() { printf '%s' "${STS_RESPONSE}" | tr -d '\n' | sed -n "s:.*<$1>\([^<]*\)</$1>.*:\1:p"; }
AWS_KEY_ID=$(sts_value AccessKeyId)
AWS_SECRET_KEY=$(sts_value SecretAccessKey)
AWS_SESSION=$(sts_value SessionToken)
if [ -z "${AWS_KEY_ID}" ] || [ -z "${AWS_SECRET_KEY}" ] || [ -z "${AWS_SESSION}" ]; then
  echo 'STS AssumeRoleWithWebIdentity returned no credentials'
  exit 1
fi
umask 077
printf 'user = "%s:%s"\nheader = "x-amz-security-token: %s"\n' "${AWS_KEY_ID}" "${AWS_SECRET_KEY}" "${AWS_SESSION}" > /tmp/opensearch-auth.conf
unset STS_RESPONSE AWS_KEY_ID AWS_SECRET_KEY AWS_SESSION
oscurl() { curl -K /tmp/opensearch-auth.conf --aws-sigv4 "aws:amz:${OS_REGION}:es" "$@"; }
{{- else if .Values.opensearch.auth.enabled }}
oscurl() { curl -u "${OPENSEARCH_USERNAME}:${OPENSEARCH_PASSWORD}" "$@"; }
{{- else }}
oscurl() { curl "$@"; }
{{- end }}
{{- end -}}

{{/*
The setup Jobs' activeDeadlineSeconds. With SigV4 it covers the STS exchange
in the oscurl preamble (up to 10s) with 15s added, staying under Helm's 300s
default hook wait for the default 260s.
*/}}
{{- define "lfx-v2-indexer-service.jobActiveDeadlineSeconds" -}}
{{- if .root.Values.opensearch.awsSigV4.enabled -}}
{{- add .job.activeDeadlineSeconds 15 -}}
{{- else -}}
{{- .job.activeDeadlineSeconds -}}
{{- end -}}
{{- end -}}
