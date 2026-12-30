#!/usr/bin/env bash
# Shared installer phases. Canonical Kubernetes objects come from the Chart.
prepare_v5() {
  local name seed key pod credentials existing old port mode
  name="${RELEASE:0:45}"; name="${name%-}"
  seed="$name-workloads"; pod="$name-bootstrap-v5"
  existing="$("$KUBECTL_BIN" -n "$NAMESPACE" get secret "$seed" --ignore-not-found -o name)" || die "无法检查 V5 工作负载配置"
  if [[ -z "$existing" ]]; then
    # Seed before touching the DB: a lost Pod can retry with the same identities.
    for key in runtime-token executor-api-token executor-gateway-token gateway-token gateway-password; do
      head -c 32 /dev/urandom | base64 | tr -d '\n' > "$WORK_DIR/$key"
    done
    "$KUBECTL_BIN" -n "$NAMESPACE" create secret generic "$seed" \
      --from-file="runtime-token=$WORK_DIR/runtime-token" --from-file="executor-api-token=$WORK_DIR/executor-api-token" \
      --from-file="executor-gateway-token=$WORK_DIR/executor-gateway-token" --from-file="gateway-token=$WORK_DIR/gateway-token" \
      --from-file="gateway-password=$WORK_DIR/gateway-password" >/dev/null
  fi
  # quickstart initializes the same database and shared bootstrap volume in its
  # API Pod, including when persistence is disabled.
  [[ "$PROFILE" == production ]] || return 0
  "$HELM_BIN" template "$RELEASE" "$SCRIPT_DIR/helm/aegisops" -n "$NAMESPACE" "${ARGS[@]}" \
    --set bootstrap.enabled=true --show-only templates/bootstrap.yaml > "$WORK_DIR/bootstrap.yaml"
  credentials="$("$KUBECTL_BIN" create --dry-run=client -f "$WORK_DIR/bootstrap.yaml" -o 'jsonpath={.spec.containers[0].env[?(@.name=="AEGISOPS_ENC_KEY")].valueFrom.secretKeyRef.name}')"
  mode="$("$KUBECTL_BIN" create --dry-run=client -f "$WORK_DIR/bootstrap.yaml" -o 'jsonpath={.metadata.annotations.aegisops\.io/migration-mode}')"
  [[ "$mode" == auto || "$mode" == external ]] || die "初始化模板迁移模式无效"
  [[ -n "$credentials" ]] || die "初始化模板缺少加密凭据引用"
  existing="$("$KUBECTL_BIN" -n "$NAMESPACE" get secret "$credentials" --ignore-not-found -o name)" || die "无法检查加密凭据"
  if [[ -z "$existing" ]]; then
    if "$HELM_BIN" status "$RELEASE" -n "$NAMESPACE" >/dev/null 2>&1; then die "升级缺少原加密凭据，禁止重新生成"; fi
    "$HELM_BIN" template "$RELEASE" "$SCRIPT_DIR/helm/aegisops" -n "$NAMESPACE" "${ARGS[@]}" \
      --show-only templates/credentials.yaml > "$WORK_DIR/credentials.yaml" || die "请先准备 credentials.existingSecret"
    "$KUBECTL_BIN" annotate --local -f "$WORK_DIR/credentials.yaml" \
      "meta.helm.sh/release-name=$RELEASE" "meta.helm.sh/release-namespace=$NAMESPACE" -o yaml | \
      "$KUBECTL_BIN" -n "$NAMESPACE" create -f - >/dev/null
  fi
  "$HELM_BIN" template "$RELEASE" "$SCRIPT_DIR/helm/aegisops" -n "$NAMESPACE" "${ARGS[@]}" \
    --show-only templates/config.yaml > "$WORK_DIR/config.yaml"
  "$KUBECTL_BIN" annotate --local --overwrite -f "$WORK_DIR/config.yaml" \
    "meta.helm.sh/release-name=$RELEASE" "meta.helm.sh/release-namespace=$NAMESPACE" -o yaml | \
    "$KUBECTL_BIN" -n "$NAMESPACE" apply -f - >/dev/null
  # Stop all API writers before the schema change. Never restart an old binary
  # automatically after a migration failure.
  for old in "$name-agent-runtime" "$name-tool-executor" "$name-access-gateway" "$RELEASE-server" "$name-platform-api"; do
    existing="$("$KUBECTL_BIN" -n "$NAMESPACE" get deployment "$old" --ignore-not-found -o name)" || die "无法检查 API 实例"
    if [[ -n "$existing" ]]; then
      "$KUBECTL_BIN" -n "$NAMESPACE" scale "$existing" --replicas=0 >/dev/null
      "$KUBECTL_BIN" -n "$NAMESPACE" rollout status "$existing" --timeout=120s >/dev/null
    fi
  done
  "$KUBECTL_BIN" -n "$NAMESPACE" delete pod "$pod" --ignore-not-found --wait=true >/dev/null
  "$KUBECTL_BIN" -n "$NAMESPACE" create -f "$WORK_DIR/bootstrap.yaml" >/dev/null
  "$KUBECTL_BIN" -n "$NAMESPACE" wait --for=condition=Ready "pod/$pod" --timeout=180s || die "V5 初始化 Pod 未就绪"
  info "执行 V5 数据库迁移、身份初始化与模型配置同步"
  if [[ "$mode" == auto ]]; then
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -- /usr/local/bin/aopsctl db migrate --config /etc/aegisops/config.yaml || die "数据库迁移失败；旧 API 保持停止，修复后重试"
  else
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -- /usr/local/bin/aopsctl db check --config /etc/aegisops/config.yaml || die "外部迁移尚未就绪；请先完成受控迁移"
  fi
  "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -- /usr/local/bin/aopsctl db prepare-v5 --config /etc/aegisops/config.yaml \
    --seed-dir /seed --output-dir /bootstrap || die "V5 初始化失败；注册种子已保留，可修复后重试"
  for key in ca.crt gateway-dsn config.yaml; do
    "$KUBECTL_BIN" -n "$NAMESPACE" exec "$pod" -- cat "/bootstrap/$key" > "$WORK_DIR/$key" || die "无法取回 V5 初始化文件 $key"
  done
  "$KUBECTL_BIN" -n "$NAMESPACE" create secret generic "$seed" --from-file="ca.crt=$WORK_DIR/ca.crt" \
    --from-file="gateway-dsn=$WORK_DIR/gateway-dsn" --dry-run=client -o yaml > "$WORK_DIR/workloads.yaml"
  "$KUBECTL_BIN" -n "$NAMESPACE" patch secret "$seed" --type=merge --patch-file "$WORK_DIR/workloads.yaml" >/dev/null
  "$KUBECTL_BIN" -n "$NAMESPACE" create secret generic "$name-runtime-model" --from-file="config.yaml=$WORK_DIR/config.yaml" \
    --dry-run=client -o yaml | "$KUBECTL_BIN" -n "$NAMESPACE" apply -f - >/dev/null
  "$KUBECTL_BIN" -n "$NAMESPACE" delete pod "$pod" --wait=true >/dev/null
  # One-time V4 service rename. Preserve an automatically allocated NodePort;
  # release it only after successful initialization and immediately before Helm.
  port="$("$KUBECTL_BIN" -n "$NAMESPACE" get service "$RELEASE-web" --ignore-not-found -o 'jsonpath={.spec.ports[0].nodePort}')" || die "无法检查旧版访问入口"
  if [[ -n "$port" ]]; then
    [[ "$port" =~ ^[0-9]+$ ]] || die "旧版 NodePort 无效"
    [[ -n "${cfg[NODE_PORT]:-}" ]] || set_bool service.nodePort "$port"
    "$KUBECTL_BIN" -n "$NAMESPACE" delete service "$RELEASE-web" --wait=true >/dev/null
  fi
}

# One-time migration of external routes belonging to this application. This
# changes only old backend references, preserving hosts, paths, TLS and owners.
migrate_v4_ingress() {
  [[ "$PROFILE" == production ]] || return 0
  local name routes ingress rule path service target location patch port
  name="${RELEASE:0:45}"; name="${name%-}"
  routes="$("$KUBECTL_BIN" -n "$NAMESPACE" get ingress -l "app=$RELEASE" -o go-template='{{range .items}}{{$name := .metadata.name}}{{range $i, $rule := .spec.rules}}{{range $j, $path := $rule.http.paths}}{{printf "%s %d %d %s\n" $name $i $j $path.backend.service.name}}{{end}}{{end}}{{if .spec.defaultBackend}}{{printf "%s -1 -1 %s\n" $name .spec.defaultBackend.service.name}}{{end}}{{end}}')" || die "无法核对旧版入口"
  while read -r ingress rule path service; do
    [[ -n "$ingress" ]] || continue
    case "$service" in "$RELEASE-server") target="$name-platform-api"; port=8080;; "$RELEASE-web") target="$name-web-console"; port=80;; *) continue;; esac
    if [[ "$rule" == -1 ]]; then location=/spec/defaultBackend/service/name; else location="/spec/rules/$rule/http/paths/$path/backend/service/name"; fi
    patch="$(printf '[{"op":"test","path":"%s","value":"%s"},{"op":"replace","path":"%s","value":"%s"},{"op":"replace","path":"%s/port","value":{"number":%s}}]' "$location" "$service" "$location" "$target" "${location%/name}" "$port")"
    "$KUBECTL_BIN" -n "$NAMESPACE" patch ingress "$ingress" --type=json --patch "$patch" >/dev/null || die "旧版入口 $ingress 迁移失败，请核对并重试"
  done <<< "$routes"
}
