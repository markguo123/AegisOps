# Skill 技能平台

适用 V4 main@45248fb。本页覆盖此前只在参考页出现路由名、却没有设计说明的一整个子系统 `internal/skills`。Skill 是**声明式的资源创建方法论与 Agent 可引用的操作知识**，它本身不执行任何动作——所有写入仍经 `create_resource` 落到 [internal/executor](../../internal/executor)。这一点由架构测试守护（Skill 模型不含执行动作字段）。

> 现行 Agent 按需取回流程见 [prompt.go](../../internal/agent/prompt.go)。通用对话的产品知识子集见 [V4.1.0 主方案](V4.1.0云原生AI助手与自助权限申请体系.md) 第 3.2 节。

## 1. 两维正交的模型

一个 Skill 由两个正交维度描述（依据 [skills/model.go](../../internal/skills/model.go)）：

| 维度 | 取值 | 含义 |
|---|---|---|
| **Type（形态）** | `structured` | 资源创建/校验的确定性规则（三期模型，YAML 声明） |
| | `procedural` | 标准 Agent 技能：`SKILL.md` 源数据 + 正文，正文视为**不可信文本**，只注入不执行 |
| **Source（来源）** | `builtin` | 与二进制一起 `go:embed` 的内置方法论 |
| | `custom` | 用户通过 YAML / SKILL.md 导入 |
| | `third-party` | 第三方，只实现 Loader/Validation 契约，不做在线市场 |

一条关键红线：**只有 `builtin` 可以设置风险基线（`Risk.Default`）**；`custom` 与 `third-party` 属受限来源，只能通过 `elevateWhen` 升档到 HIGH，**永不降档、不得伪造基线**（`IsRestrictedSource`，validator 强制）。

## 2. 两条消费路径

```mermaid
flowchart TB
    subgraph REG["skills.Registry（go:embed 内置 YAML）"]
        ST["structured Skill"]
        PR["procedural Skill"]
    end
    ST -->|"create_resource dry-run 评估清单路径"| EV["evaluator 产出 findings + 风险"]
    EV --> RISK["approval.CreateRiskFor：Escalations 只升不降"]
    RISK --> APR["进入审批与执行链路"]
    PR -->|"每项仅注入名称与描述"| CTX["聊天 system prompt 上下文"]
    PR -->|"list_skills / fetch_skill 工具"| AG["Agent 按需读取"]
```

- **structured**：[evaluator.go](../../internal/skills/evaluator.go) 用点分路径（如 `spec.template.spec.containers[].image`）遍历清单字段，命中规则产出 Skill finding 与风险；`create_resource` 的 dry-run 把这些作为提案风险与提示，交给[审批风险计算](../../internal/approval/create_risk.go)。
- **procedural** 目录按名称和描述提供摘要。匹配时由 [tools/skills.go](../../internal/tools/skills.go) 的 fetch_skill 取回所需正文。正文只作为参考，不能执行或增加权限。

## 3. 内置与导入

- 内置 Skill 经 `//go:embed skills/*.yaml` 随二进制交付，按 workload/config/storage/network/rbac 等域组织；schema 非法时启动即报错。
- 导入支持单/多篇 `SKILL.md` 与技能包 zip（[import.go](../../internal/skills/import.go)），并带 zip 炸弹防御：解压总大小 ≤16MiB、条目 ≤200、路径长度与深度受限；技能包内资产按白名单类型入库。
- 管理入口见 HTTP 路由 `GET/POST/PATCH /api/v1/skills*`（[HTTP 路由清单](../reference/HTTP路由清单.md)），Web 侧为 `SkillView`。

## 4. 不变量与改这里先看这里

| 不变量 | 说明 |
|---|---|
| Skill 不执行 | 模型无动作字段；写操作一律经 `create_resource`→executor，受审批与 RBAC 约束 |
| procedural 正文不可信 | 只作方法论上下文注入，永不执行；遵循"日志/文本按外部数据处理"的全局规则 |
| 风险只升不降 | 受限来源不得降低风险基线 |

| 变更 | 先看 |
|---|---|
| 新增内置规则域 | [skills/](../../internal/skills) YAML + schema 校验；确认 `create_resource` dry-run 能消费 |
| 调整注入策略 | [prompt.go](../../internal/agent/prompt.go) 与 [tools/skills.go](../../internal/tools/skills.go) |
| 导入格式扩展 | [import.go](../../internal/skills/import.go) 的大小/条目上限与资产白名单 |

相关：[Agent 工具契约](Agent工具契约.md)、[资源创建、变更与修复验证](资源创建变更与修复验证.md)、[信任边界与执行链路](信任边界与执行链路.md)。
