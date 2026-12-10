---
name: k8s-crashloop
description: Pod CrashLoopBackOff / 反复重启 / 容器崩溃 / OOMKilled / 启动即退出的排查方法论。用户描述 Pod 一直重启、容器起不来、Restart Count 持续增长时使用。
---

# CrashLoopBackOff 排查

## Investigation Steps

1. 用 get_resource 读取 Pod 详情，确认 `status.containerStatuses[].lastState.terminated` 的 reason、exitCode、finishedAt：
   - reason=OOMKilled → 内存超限，核对 limits 与实际用量（get_node_usage / top），不要直接断言泄漏。
   - exitCode=1/2 → 应用自身报错，必须看日志。
   - exitCode=137 且非 OOMKilled → 可能是 liveness 探针杀死或外部 SIGKILL，核对探针配置与事件。
2. get_logs 取 `instance=previous` 日志（崩溃前输出在上一实例里，当前实例日志可能为空）；多容器时逐个相关容器取。
3. get_events 按 Pod UID 过滤，关注 BackOff、Unhealthy（探针失败）、FailedMount、Failed 等 reason 与发出者。
4. 核对启动命令/args、ConfigMap/Secret 引用是否存在（Secret 只查元数据 get_secret_info）；探针 initialDelaySeconds 是否短于应用启动时间。
5. 区分「应用崩溃」与「探针误杀」：Unhealthy 事件时间戳与 terminated.finishedAt 对齐才是探针杀死的证据。

## Verification Steps

- 修复（经审批）后回读同一 Pod/新 Pod 的 `status.containerStatuses`：restartCount 不再增长、state=running 且 ready=true。
- 就绪不等于全程无中断：观察一个足够窗口（至少覆盖原崩溃间隔的 2 倍）内无新的 BackOff/Unhealthy 事件，才可报告恢复。
- 缺少验证权限时，列出已确认事实与「待验证项」，不得宣布已恢复。