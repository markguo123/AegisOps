---
name: k8s-pod-pending
description: Pod Pending / FailedScheduling / 调度失败 / 一直不调度 / PVC 挂不上的排查方法论。用户描述 Pod 卡在 Pending、节点资源不足、亲和性不满足、存储卷绑定失败时使用。
---

# Pod Pending 排查

## Investigation Steps

1. get_events 取 FailedScheduling 的完整 message：调度器会写明原因（Insufficient cpu/memory、node(s) had untolerated taint、didn't match node selector/affinity、unbound PersistentVolumeClaims）。不要停在「Pending」表面，要说清缺哪个资源、哪个标签不匹配。
2. 资源不足 → get_node_usage 核对各节点可分配量与请求量；注意 requests 与 limits 的区别，调度看 requests。
3. taint/affinity/nodeSelector → 读取 Pod spec 与候选 Node 的 taints/labels，指出具体不匹配的键值与修改方向。
4. PVC 未绑定 → get_resource 读 PVC status.phase 与事件；核对 StorageClass 是否存在、是否默认、accessModes 与容量是否可满足。 WaitForFirstConsumer 模式下 PVC Pending 是正常的，不要误报。
5. 全部节点都不可调度时检查是否有节点 NotReady / 磁盘压力（node conditions）。

## Verification Steps

- 修复（经审批）后回读 Pod：status.phase 离开 Pending，出现 Scheduled 事件与 nodeName。
- 调度成功 ≠ 应用正常：继续确认容器进入 running/ready，按 CrashLoop 或 ImagePull 方法论接力排查后续阶段。
- 无法复测时列出已知事实与待验证项。