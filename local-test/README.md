# AegisOps 本地真机验收

Windows PowerShell，在待测仓库根目录运行。日常直接启动，启动时自动检查真实 MySQL。只想检查数据库时单独运行 `./local-test/check.ps1`。

```powershell
./local-test/start.ps1
# 完成浏览器验收，确认没有进行中的请求后停止
./local-test/stop.ps1
```

打开 http://127.0.0.1:8080 ，按 [通用清单](checklist.md) 只测相关功能。静态页面来自编译时的 web/dist。前端有改动或不确定构建版本时，在启动前运行 `npm --prefix web run build`，或另开终端运行 `npm --prefix web run dev` 并访问 Vite 输出的网址。首次使用需安装 Go、Git、Node 和前端依赖。

## 首次接入

1. 默认从同级目录 `../AegisOps/local-test/env.ps1` 读取带引号的常量赋值，不执行旧脚本。其他机器可将环境变量 AEGISOPS_LOCAL_TEST_HOME 指向私有目录。使用原 MySQL 连接信息、AEGISOPS_ENC_KEY 和可选 AEGISOPS_LLM_API_KEY。不要运行旧 run.ps1，它会启动旧工作区。
2. 在授权的测试 MySQL 实例上，为 check 输出的库名单独准备空库或对应版本的脱敏测试副本。脚本替换 DSN 库名，不创建数据库，不使用原库。非空库的迁移最高版本必须匹配当前代码。空库需在本机设置 AEGISOPS_ADMIN_PASSWORD，首次启动会初始化表。不要连接生产实例。
3. 登录后在平台配置中心确认真实模型、测试集群和账号授权。新库需首次配置，已有配置可复用。仅在获授权后通过平台接入私有 kubeconfig，脚本不会自动导入。数据库探测与服务就绪不证明模型和集群可用。

## 使用边界

- 适用于 Windows、TCP MySQL 和当前迁移结构，分支名支持英文、数字、点和短横线。切换分支前先停服。stop 按进程路径、启动时间和 PID 核对后强制停止，仅用于空闲的本地测试服务。
- 私有文件留在原目录或 .local，证据仅放 .runs，禁止强制入库。config.template.yaml 是公开模板，不填凭据。
- 可直接交给协作 AI：按 local-test/README.md 用当前分支做指定功能的真机验收，复用已有环境，缺少依赖就明确记录，勿用模拟结果替代，结束时只停自己启动的服务。
