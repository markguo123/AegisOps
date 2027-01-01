{{- define "aegisops.name" -}}
{{- printf "%s" .Release.Name | trunc 45 | trimSuffix "-" -}}
{{- end -}}
{{- define "aegisops.credentials" -}}
{{- default (printf "%s-credentials" (include "aegisops.name" .)) .Values.credentials.existingSecret -}}
{{- end -}}
{{- define "aegisops.image" -}}
{{- if .Values.image.digest -}}
{{ printf "%s@%s" .Values.image.repository .Values.image.digest }}
{{- else -}}
{{ printf "%s:%s" .Values.image.repository (required "image.tag or image.digest is required" .Values.image.tag) }}
{{- end -}}
{{- end -}}
{{- define "aegisops.labels" -}}
app.kubernetes.io/name: aegisops
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: Helm
{{- end -}}
{{- define "aegisops.component" -}}
{{ printf "%s-%s" (include "aegisops.name" .root) .role }}
{{- end -}}

{{- define "aegisops.workerVolumes" -}}
{{- $root := .root -}}
{{- if ne .role "access-gateway" }}
{{- if eq $root.Values.profile "production" }}
- name: trust
  secret:
    secretName: {{ include "aegisops.name" $root }}-workloads
    items: [{key: ca.crt, path: ca.crt}]
{{- end }}
{{- end }}
{{- if or (eq .role "all") (eq .role "agent-runtime") }}
{{- if eq $root.Values.profile "production" }}
- name: model
  secret:
    secretName: {{ include "aegisops.name" $root }}-runtime-model
{{- end }}
{{- end }}
{{- range $role := list "agent-runtime" "tool-executor" "access-gateway" }}
{{- if or (eq $.role "all") (eq $.role $role) }}
{{- if eq $role "tool-executor" }}
- name: executor-tmp
  emptyDir: {medium: Memory, sizeLimit: 64Mi}
{{- end }}
- name: {{ $role }}-state
  {{- if $root.Values.persistence.enabled }}
  persistentVolumeClaim: {claimName: {{ include "aegisops.name" $root }}-{{ $role }}-id}
  {{- else }}
  emptyDir: {}
  {{- end }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "aegisops.worker" -}}
{{- $name := include "aegisops.name" .root -}}
{{- $role := .role -}}
{{- $api := printf "https://%s-control:9443" $name -}}
{{- $gateway := printf "https://%s-access-gateway:9444" $name -}}
- name: {{ $role }}
  image: {{ include "aegisops.image" .root }}
  imagePullPolicy: {{ .root.Values.image.pullPolicy }}
  securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
  {{- if eq $role "access-gateway" }}
  args: [gateway, --skip-migrations, --config, /etc/aegisops/config.yaml]
  ports: [{name: gateway, containerPort: 9444}]
  readinessProbe: {tcpSocket: {port: 9444}}
  env:
    - {name: AEGISOPS_PLATFORM_BLOBS_DRIVER, value: "off"}
    - name: AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN
      valueFrom: {secretKeyRef: {name: {{ $name }}-workloads, key: gateway-token}}
    - name: AEGISOPS_ENC_KEY
      valueFrom: {secretKeyRef: {name: {{ include "aegisops.credentials" .root }}, key: key}}
    {{- if eq .root.Values.database.driver "mysql" }}
    - name: AEGISOPS_PLATFORM_STORE_DSN
      valueFrom: {secretKeyRef: {name: {{ $name }}-workloads, key: gateway-dsn}}
    {{- end }}
  {{- else if eq $role "agent-runtime" }}
  args: [agent-runtime, --config, /model/config.yaml, --api, {{ $api | quote }}, --trust-domain, aegisops.internal, --instance, runtime1, --api-workload-id, runtime-api, --state-dir, /identity, --ca, /trust/ca.crt]
  env:
    - name: AEGISOPS_RUNTIME_API_BOOTSTRAP_TOKEN
      valueFrom: {secretKeyRef: {name: {{ $name }}-workloads, key: runtime-token}}
  {{- else }}
  args: [tool-executor, --api, {{ $api | quote }}, --gateway, {{ $gateway | quote }}, --trust-domain, aegisops.internal, --instance, worker1, --api-workload-id, executor-api, --gateway-workload-id, executor-gateway, --state-dir, /identity, --ca, /trust/ca.crt]
  env:
    - name: AEGISOPS_EXECUTOR_API_BOOTSTRAP_TOKEN
      valueFrom: {secretKeyRef: {name: {{ $name }}-workloads, key: executor-api-token}}
    - name: AEGISOPS_EXECUTOR_GATEWAY_BOOTSTRAP_TOKEN
      valueFrom: {secretKeyRef: {name: {{ $name }}-workloads, key: executor-gateway-token}}
  {{- end }}
    # Object storage belongs to the API; workers must not require its S3 secrets.
    - {name: AEGISOPS_PLATFORM_BLOBS_DRIVER, value: "off"}
  volumeMounts:
    - {name: {{ $role }}-state, mountPath: /identity}
    {{- if eq $role "tool-executor" }}
    - {name: executor-tmp, mountPath: /tmp}
    {{- end }}
    {{- if eq $role "access-gateway" }}
    - {name: config, mountPath: /etc/aegisops, readOnly: true}
    {{- if eq .root.Values.database.driver "sqlite" }}
    - {name: data, mountPath: /data}
    {{- end }}
    {{- else }}
    {{- if eq .root.Values.profile "quickstart" }}
    - {name: bootstrap, mountPath: /trust/ca.crt, subPath: ca.crt, readOnly: true}
    {{- else }}
    - {name: trust, mountPath: /trust, readOnly: true}
    {{- end }}
    {{- if eq $role "agent-runtime" }}
    {{- if eq .root.Values.profile "quickstart" }}
    - {name: bootstrap, mountPath: /model/config.yaml, subPath: config.yaml, readOnly: true}
    {{- else }}
    - {name: model, mountPath: /model, readOnly: true}
    {{- end }}
    {{- end }}
    {{- end }}
{{- end -}}
