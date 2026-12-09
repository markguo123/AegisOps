---
name: k8s-imagepullbackoff
description: Pod ImagePullBackOff / ErrImagePull / 镜像拉取失败 / 拉不到镜像的排查方法论。用户描述镜像下载失败、ErrImagePull、registry 认证失败时使用。
---

# ImagePullBackOff 排查

## Investigation Steps

1. get_events 按 Pod UID 过滤，取 Failed 事件的完整 message：它包含确切的镜像引用与失败原因（not found / unauthorized / timeout / x509），这是第一证据。
2. 核对 Pod spec 中的 image 字符串与期望是否一致（tag 拼写、registry 前缀、digest）；镜像名错误与仓库不可达是两类问题。
3. reason 含 unauthorized/denied → 检查 imagePullSecrets 引用的 Secret 是否存在于同 namespace（get_secret_info 只查元数据）；类型应为 kubernetes.io/dockerconfigjson。不得读取 Secret 值来「验证密码」。
4. reason 含 timeout/no route/x509 → 节点到 registry 的网络或证书问题；对比同节点其他 Pod 是否也拉取失败，区分单镜像问题与节点级问题。
5. 同 Deployment 多副本时，确认是否所有节点都失败还是个别节点失败（按事件 source.host 分组）。

## Verification Steps

- 修复（经审批）后回读 Pod：containerStatuses 不再出现 ImagePullBackOff/ErrImagePull，state 进入 running 或至少 waiting.reason 变为 ContainerCreating 并持续推进。
- 以「镜像成功拉取 + 容器启动」两个观测分别报告；仅事件停止不等于拉取成功。
- 无法观测后续状态时标注待验证，不得宣布已修复。