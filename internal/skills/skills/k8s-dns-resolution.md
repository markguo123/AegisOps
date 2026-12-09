---
name: k8s-dns-resolution
description: Kubernetes DNS 解析失败 / 域名解析不了 / CoreDNS 异常 / ndots / Service 名字解析超时的排查方法论。用户描述应用连不上服务名、DNS timeout、UnknownHostException 时使用。
---

# DNS 解析失败排查

## Investigation Steps

1. 先确认症状来源：应用日志里的解析错误（UnknownHostException / name resolution failed / i/o timeout）是证据；不要凭「连不上」就断定 DNS。
2. 检查 kube-system 下 CoreDNS（或 kube-dns）Pod 状态与日志：CrashLoop、OOM、`plugin/errors` 输出、上游 forward 失败。CoreDNS 副本是否都 Ready。
3. 核对 kube-dns Service 的 ClusterIP 与 EndpointSlice 是否有就绪后端；Pod 的 dnsPolicy/dnsConfig 是否被改写。
4. 检查故障 Pod 所在 namespace 的 NetworkPolicy 是否放行到 kube-system DNS 的 UDP/TCP 53；跨 namespace 访问服务名需要 FQDN（svc.ns.svc.cluster.local），短名只在同 namespace 生效。
5. ndots:5 导致外部域名多次搜索域轮询、解析慢：这是配置行为不是故障，说明权衡后再建议修改。
6. 主动连通性测试（在 Pod 内 nslookup/解析测试）只作最后手段：先完成以上被动观测；容器缺工具时按能力边界中性告知并给替代。

## Verification Steps

- 修复（经审批）后先被动复测：CoreDNS Pod ready、无新错误日志、EndpointSlice 有就绪后端。
- 再从原故障应用的位置复测同一解析/连接（应用日志不再出现解析错误，或经批准的一次性诊断命令成功），分别报告两个观测。
- 仅 CoreDNS 健康不等于业务解析恢复；缺少业务侧复测时标注待验证。