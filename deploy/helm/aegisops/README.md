# AegisOps 应用 Helm Chart

这是应用部署的唯一模板来源。MySQL 与 S3 兼容对象存储由用户自行部署和维护，本 Chart 不包含中间件。

- 快速体验：仓库根目录执行 `bash deploy/install.sh`，使用当前源码本地构建、自动准备 Helm 并按集群类型分发镜像；页面配置模型及集群。
- 生产（脚本方式，推荐）：只改仓库根目录下的 `install.env`（模板见 `deploy/install.env.example`），执行 `bash deploy/install.sh --env-file install.env --yes`；**不需要改本目录的 values**。
- 生产（原生 Helm）：复制 `values-production.yaml`（或 `values.yaml`）为私有配置，填写固定镜像版本、Secret 名与入口；字段中文注释已写在 `values.yaml`。
- 高级配置（复用已有 PVC、接管旧实例、调整资源等）只在原生 Helm values 中填写，不写进 `install.env`。
- 手动体验：`helm upgrade --install aegisops ./deploy/helm/aegisops -n aegisops --create-namespace -f deploy/helm/aegisops/values-quickstart.yaml --set image.tag=<构建或选定的镜像版本> --wait --wait-for-jobs --timeout 15m`（需自行构建并分发镜像）。
- 模板预览：`helm template` 与脚本 `--dry-run` 使用同一 Chart，包含的 Secret 必须保护；重复生成随机凭据的预览不能直接用于升级。
- 原生管理：`helm history`、`helm upgrade`、`helm rollback`。应用回滚不恢复数据库，迁移兼容性必须先确认。

MySQL 自动迁移使用独立 Job；initContainer 等待 schema，server 使用 `--skip-migrations`。SQLite 自动模式在 initContainer 初始化。
`migration.mode=external` 关闭自动迁移，由部署流水线执行迁移后应用只检查；`database.migrationSecret` 可以使用独立 DDL 账号。
PVC 与自动生成的凭据 Secret 卸载时保留。备份必须包含数据库、对象存储和 `credentials` 中的加密 key。

完整步骤、配置、原脚本实例迁移、恢复与排障见 [部署与安装手册](../../../docs/operations/安装与部署.md)。

`profile` 取 `production` 或 `quickstart`，分别对应 `values-production.yaml` 与 `values-quickstart.yaml`。生产将 Web Console、Platform API、Agent Runtime、Tool Executor 和 Access Gateway 分成五个 Deployment。快速体验将 API 和三个内部组件合装在一个 Pod，Web 页面由 API 托管。安装和升级脚本统一由 `--profile` 选择预设。旧 `FORM` 的生产配置可改成 `PROFILE=production`，快速体验配置可改成 `PROFILE=quickstart`。内部工作负载注册和模型 Secret 由统一安装器准备。原生 Helm/GitOps 需要先执行同样的初始化：生产用 bootstrap.enabled=true 渲染的临时 Pod 调用 db prepare-v5，向工作负载 Secret 合并 CA/只读 DSN，并提供 Runtime 模型 Secret；最终 Release 保持 bootstrap.enabled=false。quickstart 需要先提供注册种子 Secret，由 Pod 内 initContainer 初始化。普通安装升级推荐使用 deploy/install.sh，具体令牌键和主体仍以 V5 服务间契约及开发计划为准。
