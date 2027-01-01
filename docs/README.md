# AegisOps 文档中心

## 开发协作

[工程总则与安全红线](../AGENTS.md) · [工程目录](../README.md#工程目录) · [复用与来源](CREDITS.md) · [文档写作规范](project/文档写作规范.md)

| 要查找或更新的内容 | 位置 |
|---|---|
| 长期协作规则、架构职责、安全及质量底线 | 根目录 AGENTS.md，由所有开发者共用 |
| 当前任务、负责人、依赖、进度、验收结论和交接 | 下方对应版本的开发计划。大段证据按计划链接到脱敏报告 |
| 产品行为、技术决策、接口和风险 | 对应版本的架构专题。设计变更同步更新契约、风险及复用记录 |
| 用户操作、安装运维、接口参考 | guides、operations、reference |
| 发布记录、构建手册、历史材料 | project 和 archive。历史材料仅供追溯 |

模型更换或跨工具接手时按本页导航读取当前计划，并核对实际工作区。个人规划、模型记忆、调试记录和本地工具缓存不承担项目交接职责。

## V5 开发

- [04F 最终整改裁决与 Sol 实施单](architecture/V5/18-V5核心能力复核与1.5-R整改裁决.md)

- [产品与架构总纲](architecture/V5/01-v5.0.0产品与架构总纲.md)
- [开发计划与进度](architecture/V5/05-v5.0.0开发计划与进度.md) · [大模块验收规则](architecture/V5/05-v5.0.0开发计划与进度.md#v5-大模块验收规则)
- [控制面与组件职责](architecture/V5/02-Web平台服务拆分与运维控制面.md) · [架构风险](architecture/V5/11-V5架构风险与实施护栏.md) · [工具边界与退役裁决](architecture/V5/17-S3-04工具边界与退役裁决.md)
- [V5 对外接口契约](architecture/V5/06-V5对外接口契约.md)与[V5 服务间接口契约](architecture/V5/07-V5服务间接口契约.md)

## V4.1.0 设计与实施

[体验离线交互原型](assets/V4.1.0.html) · [首页截图](assets/images/v410-home.png)

- [产品、UI/UX 与权限申请统一主方案](architecture/V4.1.0云原生AI助手与自助权限申请体系.md) · [开发计划与验收](project/V4.1.0开发计划与进度.md)
- 新名称与旧版界面对应关系见主方案第 1.2 节。V4.1.0 通用对话和自助申请实现已纳入 V5 基线，发布记录见开发计划。

## 了解产品

- [V4 产品总览](product/V4产品总览.md)
- [产品术语与概念](product/产品术语与概念.md)

## 安装与验收

- [标准本地验收流程与脚本](../local-test/README.md) · 跨版本复用，真实配置和验收产物不入库
- [安装与部署](operations/安装与部署.md) · 快速体验、生产安装、验收、升级、恢复与排障

## 开始使用

- [首次巡检与阅读报告](guides/首次巡检与阅读报告.md)
- [使用 AI 助手与处理审批](guides/使用AI助手与处理审批.md)
- [申请权限与处理申请（V4.1）](guides/申请权限与处理申请.md)

## V4 全局设计

- [项目总架构](architecture/整体架构.md) · 入口、分层、部署与两条主链路
- [部署与数据架构](architecture/部署与数据架构.md) · 部署单元、持久化与故障影响
- [巡检与 AI 助手双引擎](architecture/巡检与AI助手双引擎.md) · 两条产品主链路的职责与实现入口
- [安全架构](architecture/安全架构.md) · 平台、集群、模型与输出的信任边界
- [信任边界与执行链路](architecture/信任边界与执行链路.md) · 身份、授权、审批、执行、Secret 与出口的连贯链路
- [Secret 诊断与明文展示](architecture/Secret诊断与明文展示.md) · 敏感数据读取及流转

文档迁移见 [V4 重构计划](project/V4文档重构计划.md)；写法与验收见 [文档写作规范](project/文档写作规范.md)。

Agent 技术专题见[V4 Agent 通用能力优化方案](project/V4Agent通用能力优化方案.md)（回合交付契约、exec 三层、能力边界与数据销毁授权、Skills 与验证、证据完整性、四态语义）。实施范围以对应代码和验收记录为准。

AegisOps 是云原生 AI 助手与智能运维平台。本文档中心按「面向谁、解决什么」组织文档，正文一律 Markdown，可执行产物与静态素材统一放 `assets/`。

## 目录导航

| 目录 | 内容 |
|---|---|
| [product/](product/V4产品总览.md) | V4 产品能力与术语 |
| [architecture/](architecture/整体架构.md) | 系统架构与领域设计 |
| [operations/](operations/安装与部署.md) | 部署、升级、恢复与排障 |
| [guides/](guides/首次巡检与阅读报告.md) | 巡检、AI 助手与审批操作 |
| [reference/](reference/V4配置入口.md) | 配置、数据模型、平台 API 与 Chat 事件 |
| [project/](project/V4文档重构计划.md) | 迁移计划与专题处置记录 |
| [archive/](archive/README.md) | 历史原稿与替代入口 |

历史方案及项目记录统一见[归档索引](archive/README.md)。

## 现行专题

- [Chat 会话与恢复](architecture/Chat会话与恢复.md)
- [Agent 工具契约](architecture/Agent工具契约.md)与[工具参考](reference/Agent工具参考.md)
- [巡检档位、采集覆盖与报告结论](architecture/巡检档位覆盖与报告.md)
- [资源创建、变更与修复验证](architecture/资源创建变更与修复验证.md)
- [身份、角色与资源授权](architecture/身份角色与资源授权.md)
- [多集群接入与执行](architecture/多集群接入与执行.md)
- [MCP 接入架构](architecture/MCP接入架构.md)
- [Skill 技能平台](architecture/Skill技能平台.md)
- [前端架构](architecture/前端架构.md)

## 接口与验证

- [产品 API 文档](reference/产品API.md)

- [平台 HTTP API](reference/平台HTTP-API.md)及 [HTTP 路由清单](reference/HTTP路由清单.md)
- [数据模型与字段来源](reference/数据模型与字段来源.md)
- [开发验证与准出](project/V4开发验证与准出.md)
- [架构决策记录](architecture/decisions/V4架构决策记录.md)

- [构建与测试手册](project/构建与测试手册.md)
- [部署冒烟验证](operations/E2E冒烟验证.md)
