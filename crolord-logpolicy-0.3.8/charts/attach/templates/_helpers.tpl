{{- define "crolord-logpolicy-attach.batchPolicyName" -}}
{{- $identity := printf "%s/%s" .release .target -}}
{{- $prefix := printf "%s-%s" .release .target | replace "." "-" | trunc 46 | trimAll "-" -}}
{{- printf "%s-%s" $prefix ($identity | sha256sum | trunc 16) -}}
{{- end -}}
