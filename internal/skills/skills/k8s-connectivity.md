---
name: k8s-connectivity
description: Pod 之间 / 服务之间网络不通、连接超时、连接被拒、NetworkPolicy 拦截、Cilium/Hubble 丢包的排查方法论。用户描述访问不通、connection refused、timeout、网络策略问题时使用。
---

# 连通性排查（被动观测优先）

方法论顺序借鉴 HolmesGPT cilium toolset llm_instructions：先被动观测，主动连通性测试只作最后手段（可能耗时 5 分钟以上）。快照类观测是即时的，永远先用它们了解当前状态。

## Investigation Steps（按序，前一步有结论即可停止）

1. CNI/网络组件状态：kube-system 下 CNI agent（Cilium/Calico/Flannel 等）Pod 是否 Ready、有无重启与错误日志。非 Cilium 集群没有 Hubble 时，如实说明该观测手段不可用及原因，跳到下一步，不要臆造流数据。
2. 流观测（仅 Cilium 且 Hubble 可用时）：经批准的只读观测查看 DROPPED 流与 policy-verdict，确认丢包发生在哪一跳、被哪条策略丢弃。
3. NetworkPolicy：读取源/目标 namespace 的策略，核对 podSelector、ingress/egress 端口与协议；默认拒绝 + 未放行是最常见根因。
4. Service/EndpointSlice：目标 Service 是否有就绪后端；端口映射（port/targetPort）是否正确；Pod ready 但探针未过也会摘除后端。
5. 数据面状态（有权限且工具可达时）：节点上的转发/负载均衡映射、conntrack 等只读快照。节点级 kubectl debug 不在本平台能力内，需要时说明边界并给替代。
6. 连通性测试只在以上都无法定论时作为最后手段：经审批、限定单次、明确超时；优先被动证据（应用日志中的 connection refused/timeout 时间戳与策略变更时间对齐）。

给出具体可执行的修复（改哪条策略、放行哪个端口），不要泛泛建议「检查网络」。

## Verification Steps

- 修复（经审批）后先被动复测：策略/后端/组件状态回读符合预期，应用日志不再出现新的连接错误。
- 再从原故障发起方复测同一连接（经批准的一次性测试或用户实测），分别报告提交结果、目标状态、原症状复测三个观测。
- 无法主动复测时明确列出待验证项，不得以「策略已改」宣布连通恢复。