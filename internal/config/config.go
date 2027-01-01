// Package config loads and validates AegisOps configuration.
// Precedence: CLI overrides > ENV > YAML file > defaults (FR-002).
package config

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/spf13/viper"
)

// Config is the root configuration document.
type Config struct {
	Kubernetes KubernetesConfig `mapstructure:"kubernetes"`
	LLM        LLMConfig        `mapstructure:"llm"`
	Scan       ScanConfig       `mapstructure:"scan"`
	Report     ReportConfig     `mapstructure:"report"`
	Rules      RulesConfig      `mapstructure:"rules"`
	Agent      AgentConfig      `mapstructure:"agent"`    // 二期 Agent
	WebUI      WebUIConfig      `mapstructure:"webui"`    // 二期 Web UI
	MCP        MCPConfig        `mapstructure:"mcp"`      // 二期 MCP 预留
	Platform   PlatformConfig   `mapstructure:"platform"` // 四期平台静态启动基线（P6.12）
}

// KubernetesConfig controls cluster access (FR-003).
type KubernetesConfig struct {
	TargetID     string                    `json:"-" mapstructure:"-"`
	RequestCheck func(*http.Request) error `json:"-" mapstructure:"-"`
	// TargetBound 是运行期标记（P12.2），不来自配置文件：平台会话把目标
	// kubeconfig 临时文件写进 Kubeconfig 后置为 true，执行器据此拒绝无法证明
	// 目标边界的 shell 与目标覆盖参数。
	TargetBound bool `json:"-" mapstructure:"-"`
	// TargetCheck 是运行期的目标前置校验（P12.2）：每次 kubectl 子进程执行前
	// 重新核验用户授权、集群存在性与凭据版本。凭据轮换或撤权后旧命令与旧批准
	// 立即失效，而不是等下一个 15s 看护周期。
	TargetCheck func(context.Context) error `json:"-" mapstructure:"-"`
	Kubeconfig  string                      `mapstructure:"kubeconfig"` // empty = loading rules (KUBECONFIG or ~/.kube/config)
	Context     string                      `mapstructure:"context"`
	Namespace   string                      `mapstructure:"namespace"`
	KubectlPath string                      `mapstructure:"kubectl_path"` // 二期：kubectl 二进制路径（空 = PATH 查找）
	Timeout     time.Duration               `mapstructure:"timeout"`
	QPS         float32                     `mapstructure:"qps"`
	Burst       int                         `mapstructure:"burst"`
}

// LLMConfig controls the OpenAI-compatible endpoint (FR-015).
const ModelAPIChatCompletions = "openai-chat-completions"

type ChatModel struct {
	Name          string `json:"name,omitempty" mapstructure:"name"`
	ID            string `json:"id" mapstructure:"id"`
	ContextWindow int    `json:"context_window" mapstructure:"context_window"`
}

type ModelProfile struct {
	Temperature    *float64 `json:"temperature,omitempty" mapstructure:"temperature"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty" mapstructure:"timeoutSeconds"`
	ThinkingMode   string   `json:"thinkingMode,omitempty" mapstructure:"thinkingMode"`
	ID             string   `json:"id" mapstructure:"id"`
	Name           string   `json:"name" mapstructure:"name"`
	Model          string   `json:"model" mapstructure:"model"`
	Endpoint       string   `json:"endpoint" mapstructure:"endpoint"`
	APIKey         string   `json:"apiKey" mapstructure:"apiKey"`
	APIFormat      string   `json:"apiFormat" mapstructure:"apiFormat"`
	ContextWindow  int      `json:"contextWindow" mapstructure:"contextWindow"`
	MaxTokens      int      `json:"maxTokens" mapstructure:"maxTokens"`
}

func ValidateModelProfiles(profiles []ModelProfile) error {
	for _, p := range profiles {
		if (p.Temperature != nil && (*p.Temperature < 0 || *p.Temperature > 2)) || p.TimeoutSeconds < 0 || p.TimeoutSeconds > 3600 || (p.ThinkingMode != "" && p.ThinkingMode != "enabled" && p.ThinkingMode != "disabled") {
			return fmt.Errorf("模型高级参数超出范围")
		}
	}
	if len(profiles) > 50 {
		return fmt.Errorf("最多添加 50 个模型")
	}
	seen := make(map[string]bool, len(profiles))
	for _, entry := range profiles {
		endpoint, err := url.Parse(entry.Endpoint)
		if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") ||
			endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.ForceQuery {
			return fmt.Errorf("模型接口地址必须是有效的 HTTP(S) 基础地址")
		}
		if !strings.HasPrefix(entry.ID, "profile_") || seen[entry.ID] ||
			strings.TrimSpace(entry.Name) == "" || strings.TrimSpace(entry.Model) == "" ||
			len(entry.Name) > 128 || len(entry.Model) > 256 || len(entry.APIKey) > 4096 {
			return fmt.Errorf("模型名称、模型 ID 或 API Key 无效")
		}
		if entry.APIFormat != ModelAPIChatCompletions {
			return fmt.Errorf("不支持该 API 格式")
		}
		if entry.ContextWindow < 8192 || entry.ContextWindow > 4194304 || entry.MaxTokens <= 0 || entry.MaxTokens >= entry.ContextWindow {
			return fmt.Errorf("上下文窗口需在 8192 到 4194304 之间，输出上限必须小于总窗口")
		}
		seen[entry.ID] = true
	}
	return nil
}

func ValidateChatModels(models []ChatModel) error {
	if len(models) > 50 {
		return fmt.Errorf("最多配置 50 个AI 助手模型")
	}
	seen := make(map[string]bool, len(models))
	for _, entry := range models {
		if entry.ID == "" || len(entry.ID) > 256 || strings.TrimSpace(entry.ID) != entry.ID || seen[entry.ID] ||
			entry.ContextWindow < 8192 || entry.ContextWindow > 4194304 {
			return fmt.Errorf("模型 ID 不能为空或重复，上下文窗口需在 8192 到 4194304 之间")
		}
		seen[entry.ID] = true
	}
	return nil
}

type LLMConfig struct {
	ModelProfiles    []ModelProfile    `mapstructure:"model_profiles"`
	DefaultChatModel string            `mapstructure:"default_chat_model"`
	ScanModel        string            `mapstructure:"scan_model"`
	APIFormat        string            `mapstructure:"api_format"`
	ChatModels       []ChatModel       `mapstructure:"chat_models"`
	Enabled          bool              `mapstructure:"enabled"`
	Endpoint         string            `mapstructure:"endpoint"`
	APIKey           string            `mapstructure:"api_key"`
	Model            string            `mapstructure:"model"`
	Temperature      float64           `mapstructure:"temperature"`
	MaxTokens        int               `mapstructure:"max_tokens"`
	MaxInputTokens   int               `mapstructure:"max_input_tokens"`
	MaxTotalTokens   int               `mapstructure:"max_total_tokens"`
	MaxFindings      int               `mapstructure:"max_findings"`
	Timeout          time.Duration     `mapstructure:"timeout"`
	Stream           bool              `mapstructure:"stream"`           // chat 流式输出（true = SSE 逐 token 推送到终端/Web）
	Thinking         map[string]string `mapstructure:"thinking"`         // 标准思考参数，例如 {type: enabled}
	ReasoningFields  []string          `mapstructure:"reasoning_fields"` // 可选：SSE delta 中的思考字段名
}

// ScanConfig controls collection behaviour (FR-004, FR-022, FR-024).
type ScanConfig struct {
	Concurrency       int               `mapstructure:"concurrency"`
	Phase2Concurrency int               `mapstructure:"phase2_concurrency"`
	Thinking          map[string]string `mapstructure:"thinking"` // 一期 Scan 的思考参数，例如 {type: enabled}

	CollectLogs         bool          `mapstructure:"collect_logs"`
	CollectPreviousLogs bool          `mapstructure:"collect_previous_logs"`
	CollectEvents       bool          `mapstructure:"collect_events"`
	MaxLogLines         int           `mapstructure:"max_log_lines"`
	MaxLogBytes         int           `mapstructure:"max_log_bytes"`
	MaxLogLineBytes     int           `mapstructure:"max_log_line_bytes"`
	PodLogsTimeout      time.Duration `mapstructure:"pod_logs_timeout"`
	Timeout             time.Duration `mapstructure:"timeout"`
}

// ReportConfig controls report output (FR-019).
type ReportConfig struct {
	Directory string `mapstructure:"directory"`
	Format    string `mapstructure:"format"` // markdown | json | yaml
}

// RulesConfig enables or disables rules by name (FR-013).
type RulesConfig struct {
	Enabled  []string `mapstructure:"enabled"`
	Disabled []string `mapstructure:"disabled"`
}

// AgentConfig 控制二期 Agent（需求规格 §24）。
type AgentConfig struct {
	RuntimeConcurrency int           `mapstructure:"runtime_concurrency"`
	MaxIterations      int           `mapstructure:"max_iterations"`
	MaxToolCalls       int           `mapstructure:"max_tool_calls"`
	Timeout            time.Duration `mapstructure:"timeout"`
	// ClosingWindow 是软预算到期后的收口窗口：用独立 context 强制模型给出部分结论。
	ClosingWindow   time.Duration `mapstructure:"closing_window"`
	ToolCalling     string        `mapstructure:"tool_calling"`  // native | shim | auto
	ApprovalMode    string        `mapstructure:"approval_mode"` // strict | smart（Phase C 才启用 smart）
	RequireApproval bool          `mapstructure:"require_approval"`
	SkipPermissions bool          `mapstructure:"skip_permissions"`
	DenyOps         []string      `mapstructure:"deny_ops"`
	ResultMaxBytes  int           `mapstructure:"result_max_bytes"`
	TurnMaxBytes    int           `mapstructure:"turn_max_bytes"`
	CmdMaxBytes     int           `mapstructure:"cmd_max_bytes"`
	HistoryTurns    int           `mapstructure:"history_turns"`
	ContextWindow   int           `mapstructure:"context_window"`
	SessionDir      string        `mapstructure:"session_dir"`
	AuditDir        string        `mapstructure:"audit_dir"`
	// SessionMaxBytes caps one session body as it is written to the platform store
	// (P8.6, ADR-046). Session bodies stay in MySQL: externalizing them to the object
	// store would just move the write amplification into the bucket, so growth is
	// bounded here instead. Zero or negative falls back to DefaultSessionMaxBytes.
	SessionMaxBytes int64 `mapstructure:"session_max_bytes"`
	// AuditFileCopy keeps the per-session audit JSONL file in addition to the
	// platform audit table (P8.0). The platform DB is the source of truth; the
	// file is an optional copy. Default true keeps existing deployments intact,
	// and CLI mode (no platform store) always writes it.
	AuditFileCopy bool          `mapstructure:"audit_file_copy"`
	DisabledTools []string      `mapstructure:"disabled_tools"`
	Create        CreateConfig  `mapstructure:"create"`
	Secret        SecretConfig  `mapstructure:"secret"`
	ExecPod       ExecPodConfig `mapstructure:"exec_pod"`
	Usage         UsageConfig   `mapstructure:"usage"`
}

// UsageConfig 是按用户计量的基础对话额度（V4.1.0 步骤 2）。三个维度都是
// 平台级配置、对每个用户分别计量；某个维度为 0 表示该维度不限制。
// 它是运行约束而不是授权：额度用尽只停止继续调用模型，不改变 Kubernetes 权限。
type UsageConfig struct {
	Enabled bool `mapstructure:"enabled"`
	// RequestsPerMinute 是每个用户滑动一分钟窗口内的对话回合上限。
	RequestsPerMinute int `mapstructure:"requests_per_minute"`
	// ConcurrentTurns 是每个用户同时进行中的对话回合上限。
	ConcurrentTurns int `mapstructure:"concurrent_turns"`
	// TokenBudgetPerDay 是每个用户每个自然日的模型 token 上限（输入+输出）。
	TokenBudgetPerDay int `mapstructure:"token_budget_per_day"`
}

type ExecPodConfig struct {
	TimeoutSeconds           int `mapstructure:"timeout_seconds"`
	MaxTimeoutSeconds        int `mapstructure:"max_timeout_seconds"`
	MaxOutputBytes           int `mapstructure:"max_output_bytes"`
	MaxConcurrentPerInstance int `mapstructure:"max_concurrent_per_instance"`
	MaxConcurrentPerUser     int `mapstructure:"max_concurrent_per_user"`
}

// CreateConfig controls the Phase 3 resource-creation capability
// (docs/RESOURCE_CREATE_DESIGN.md, docs/DEVELOPMENT_PLAN_三期.md R0.2).
type CreateConfig struct {
	// Enabled turns the create_resource tool on/off. Disabled tools are removed
	// from the LLM tool registry at assembly time.
	Enabled bool `mapstructure:"enabled"`
	// DenyKinds is a hard blacklist of kinds that can never be created
	// (D-11: the only kind-level restriction; empty = no extra blacklist).
	DenyKinds []string `mapstructure:"deny_kinds"`
	// AllowKinds optionally narrows creation to a whitelist. Empty means
	// "no whitelist": every kind not in DenyKinds is accepted.
	AllowKinds []string `mapstructure:"allow_kinds"`
	// ClusterKinds lists cluster-scoped kinds the operator authorizes for
	// creation. Empty means cluster-scoped creation is refused (D-11 gate).
	ClusterKinds []string `mapstructure:"cluster_kinds"`
	// MaxObjectsPerCall caps how many objects a single call may carry (D-10).
	MaxObjectsPerCall int `mapstructure:"max_objects_per_call"`
	// MaxManifestBytes caps the manifest size of a single call (D-10).
	MaxManifestBytes int `mapstructure:"max_manifest_bytes"`
}

// SecretConfig controls the Secret create channel and structured on-demand
// diagnostic reads. Broad kubectl Secret dumps remain forbidden; reads never
// persist plaintext and every non-model exit stays redacted.
type SecretConfig struct {
	// Access is "off" (no Secret creation/read), "create_only" (create with
	// values that never enter the LLM context), or "read_on_demand" (creation
	// plus structured, per-key diagnostic reads after explicit approval).
	// "read_write" is intentionally rejected because it is too broad.
	Access string `mapstructure:"access"`
	// ReadApproval retains the legacy configuration field. Agent reads always
	// require per-call human consent; the old auto value is treated as always.
	// Dedicated authorized UI reveal uses a separate non-persistent response.
	ReadApproval string `mapstructure:"read_approval"`
}

// Secret access modes (agent.secret.access). read_write is intentionally absent.
const (
	SecretAccessOff          = "off"
	SecretAccessCreateOnly   = "create_only"
	SecretAccessReadOnDemand = "read_on_demand"
)

// Secret read approval modes (agent.secret.read_approval).
const (
	SecretReadApprovalAlways = "always"
	SecretReadApprovalAuto   = "auto"
)

// WebUIConfig 控制二期 Web UI 监听地址。
type WebUIConfig struct {
	Addr string `mapstructure:"addr"`
}

// MCPConfig 是 MCP 客户端预留配置（v1 只解析，不连接）。
type MCPConfig struct {
	Enabled bool              `mapstructure:"enabled"`
	Servers []MCPServerConfig `mapstructure:"servers"`
}

// MCPServerConfig 描述一个 MCP 服务器（stdio 或 http）。
type MCPServerConfig struct {
	Name          string            `mapstructure:"name"`
	Command       string            `mapstructure:"command"`
	Args          []string          `mapstructure:"args"`
	Env           map[string]string `mapstructure:"env"`
	URL           string            `mapstructure:"url"`
	Transport     string            `mapstructure:"transport"`
	Headers       map[string]string `mapstructure:"headers"`
	AllowedTools  []string          `mapstructure:"allowed_tools"`
	ReadOnlyTools []string          `mapstructure:"read_only_tools"`
	AllowHTTP     bool              `mapstructure:"allow_http"`
	Disabled      bool              `mapstructure:"disabled"`
}

// PlatformConfig 是四期平台运行时的静态启动基线（P6.12）。
// 口径：动态业务配置（model/skill/approval/memory/retention/mcp/ops）的
// 唯一事实来源是 DB settings 表；本段只承载"这台实例想跑成什么样"的启动参数
// （监听地址/存储/管理员账号），修改需改配置文件并重启服务生效。
type PlatformConfig struct {
	// SelfServiceEnabled controls new application writes; history and grants survive disabling it.
	SelfServiceEnabled bool                 `mapstructure:"self_service_enabled"`
	Server             PlatformServerConfig `mapstructure:"server"`
	Store              PlatformStoreConfig  `mapstructure:"store"`
	// Blobs 是二进制对象后端（附件/报告产物/可选会话正文外置，P8.1 / D-32）。
	Blobs PlatformBlobsConfig `mapstructure:"blobs"`
	Auth  PlatformAuthConfig  `mapstructure:"auth"`
	Exec  PlatformExecConfig  `mapstructure:"exec"`
	// Internal 是 V5 内部服务面（组件 mTLS 控制 API）的静态启动参数。
	Internal PlatformInternalConfig `mapstructure:"internal"`
	// Gateway 是 V5 exec Gateway 独立进程的静态启动参数。
	Gateway PlatformGatewayConfig `mapstructure:"gateway"`
}

// PlatformGatewayConfig 控制 exec Gateway 独立部署（V5 S1）。Gateway 是唯一
// 持有并解密目标集群凭据的组件，因此它是单独进程、单独副本组，不与 API 同进程。
// 它的组件证书同样由内部服务面签发：先用一次性 bootstrap token 换取客户端身份，
// 再用该身份为自己申请带 ServerAuth 的监听证书（名字必须出现在 API 的
// platform.internal.names 白名单里）。bootstrap token 只从环境变量
// AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN 读取，不写配置文件。
type PlatformGatewayConfig struct {
	Enabled     bool   `mapstructure:"enabled"`
	Addr        string `mapstructure:"addr"`
	StateDir    string `mapstructure:"state_dir"`
	TrustDomain string `mapstructure:"trust_domain"`
	Instance    string `mapstructure:"instance"`
	// Names 是 Gateway 监听证书要覆盖的拨号名（如 Service DNS 名），必须同时
	// 出现在 API 的 platform.internal.names 里，否则签发被拒。
	Names []string `mapstructure:"names"`
	// InternalAPI 是控制 API 的内部 HTTPS 基址，用于注册、续期与申请监听证书。
	InternalAPI string `mapstructure:"internal_api"`
	// WorkloadID 是控制 API 里已登记的 Gateway 工作负载标识。
	WorkloadID string `mapstructure:"workload_id"`
}

// PlatformInternalConfig 控制内部服务面监听（V5 S1）。与 platform.server 分开
// 监听是安全边界：业务 API 走用户网络，控制 API 只接受组件 mTLS 身份。
// 证书不由运维预置：工作负载 CA 的私钥存在平台配置库里（加密），只有本进程
// 能签发，因此本进程在 state_dir 里维护 ca.crt/server.crt/server.key 并在
// 半寿命时自签续期；state_dir 必须落在持久卷上，否则重启会带出新的服务证书。
type PlatformInternalConfig struct {
	APIStreamPeers []string `mapstructure:"api_stream_peers"`
	Enabled        bool     `mapstructure:"enabled"`
	Addr           string   `mapstructure:"addr"`
	StateDir       string   `mapstructure:"state_dir"`
	TrustDomain    string   `mapstructure:"trust_domain"`
	// Instance 标识本 API 副本；空值取主机名。工作负载主体形如
	// spiffe://{trust_domain}/api/api/{instance}。
	Instance string `mapstructure:"instance"`
	// Names 是组件拨号时使用的额外主机名（DNS 或 IP），会写进监听证书 SAN。
	// 实例名、主机名、localhost 与监听地址本身已自动包含；这里只补
	// Service 名一类配置里看不出来的名字。
	Names []string `mapstructure:"names"`
	// Gateways 列出 API 主动推送撤权事件时要直连的 Gateway 副本端点（V5 S1）。
	// 撤权广播按副本独立确认，列一个 Service 名只会命中任意一个副本，因此这里
	// 必须逐个副本列全。留空表示本次部署没有 exec Gateway：撤权广播不启动，
	// 其余通知也不经此路径投递。
	Gateways []PlatformGatewayPeerConfig `mapstructure:"gateways"`
}

// PlatformGatewayPeerConfig describes one Gateway replica that the API pushes
// revocations to. The replica's workload identity is derived, not configured:
// every Gateway enrolls as spiffe://{trust_domain}/gateway/gateway/{instance}.
// Endpoint must be an https origin whose host the replica's listener
// certificate covers (one of platform.gateway.names).
type PlatformGatewayPeerConfig struct {
	Instance string `mapstructure:"instance"`
	Endpoint string `mapstructure:"endpoint"`
}

// PlatformExecConfig 控制命令执行通道（P6.3 / D-33 / ADR-044 v1.1）。
// 它是静态启动参数：改它要改配置文件并重启，不进配置中心页面（7 组动态键不含它）。
type PlatformExecConfig struct {
	// ShellEnabled 决定含 shell 构造（管道、串联、重定向、命令替换、heredoc）的
	// kubectl 命令能否进入执行。默认 true，与本地 CLI 的执行能力对齐：安全不靠
	// "镜像里没有 shell"，而靠 shell 命令必须经真人审批、且不被 --skip-permissions
	// 免除（AGENTS.md）。
	// 部署在无 shell 镜像变体（Dockerfile.distroless）时置 false：executor 在构造
	// exec.Cmd **之前**拒绝并返回可指导文案，argv 直调与 client-go 写通道不受影响，
	// 也不会再把 "bash: executable file not found" 这类环境错误抛给模型。
	ShellEnabled bool `mapstructure:"shell_enabled"`
}

// PlatformServerConfig 控制平台 HTTP 服务监听参数。
type PlatformServerConfig struct {
	PublicURL         string            `mapstructure:"public_url"`
	AllowLoopbackHTTP bool              `mapstructure:"allow_loopback_http"`
	Addr              string            `mapstructure:"addr"`
	TLS               PlatformTLSConfig `mapstructure:"tls"`
	// StaticEnabled 控制是否由本进程托管内嵌前端产物（P6.1/P6.11，D-26）：
	// true = 形态 A 一体化（单端口同时提供 SPA 与 API）；false = 形态 B 纯 API
	// （静态资源交给独立前端镜像/Nginx）。
	StaticEnabled bool `mapstructure:"static_enabled"`
}

// PlatformTLSConfig 控制平台服务 HTTPS 监听。
type PlatformTLSConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	CertFile string `mapstructure:"cert_file"`
	KeyFile  string `mapstructure:"key_file"`
}

// PlatformStoreConfig 控制平台持久化存储（P6.1 / D-31）。
// 主路径是 mysql（DSN 经 Secret 注入）；sqlite 作为单机/离线兜底，
// 兜底时 sqlite_path 必须落在持久卷上，禁止使用容器可写层。
type PlatformStoreConfig struct {
	Driver     string `mapstructure:"driver"`
	SQLitePath string `mapstructure:"sqlite_path"`
	// DSN 是 mysql 驱动的 go-sql-driver 连接串，必须带 parseTime=true
	// （TIMESTAMP 需要扫描为 time.Time）。口令等敏感值只经环境变量/Secret 注入，
	// 不写入配置文件与日志。
	DSN string `mapstructure:"dsn"`
}

// 存储驱动取值（platform.store.driver）。
const (
	StoreDriverSQLite = "sqlite"
	StoreDriverMySQL  = "mysql"
)

// IsMySQL 报告当前配置是否使用 MySQL 驱动（空值按兜底驱动 sqlite 处理）。
func (p PlatformStoreConfig) IsMySQL() bool {
	return strings.EqualFold(strings.TrimSpace(p.Driver), StoreDriverMySQL)
}

// PlatformAuthConfig 控制平台内建账号与登录会话参数。
type PlatformAuthConfig struct {
	// AllowQuickstartHTTP permits plain HTTP only for explicitly opted-in experience installations.
	AllowQuickstartHTTP bool          `mapstructure:"allow_quickstart_http"`
	AdminUsername       string        `mapstructure:"admin_username"`
	TokenTTL            time.Duration `mapstructure:"token_ttl"`
	SessionStore        string        `mapstructure:"session_store"` // memory（本期）
	// OIDCCAFile 是企业 IdP（OIDC）证书链根 CA 的 PEM 文件路径，用于对接内部自建
	// CA 签发的 IdP：OIDC discovery、令牌交换与 JWKS 拉取都在系统信任链之上追加这批
	// 根证书。只增不减，公网 IdP 照旧可信；刻意不提供「跳过证书校验」开关——那等于
	// 接受任意来源签发的身份令牌。留空 = 仅用镜像系统信任链。
	// 值是容器内路径，部署时由 aegisops-config 卷提供（见 deploy/base/configmap.yaml）。
	OIDCCAFile string `mapstructure:"oidc_ca_file"`
	// OIDCDisablePKCE 是「企业 IdP 自己把 PKCE 处理坏了」时的兼容开关：true 时授权请求
	// 不带 code_challenge、令牌交换不带 code_verifier。默认 false。
	// 只在现场 IdP 声称支持 PKCE、实际却不保存 challenge（例：某些 Dex 分支把 PKCE 参数
	// 丢掉，或把 code_challenge_method 落成 plain 又拿空 challenge 去比对）时打开，
	// 表现为单点登录每次都在令牌交换那一步被拒。关掉 PKCE 会削弱授权码被截获后的防线，
	// 因此必须同时保留 HTTPS 入口与一次性短寿命登录事务，且不要把开关写进公网部署。
	OIDCDisablePKCE bool `mapstructure:"oidc_disable_pkce"`
	// OIDCAllowMissingNonce 是「企业 IdP 收到 nonce 却不回传」时的兼容开关：true 时只容忍
	// id_token 完全没有 nonce 声明这一种情形，且追加「iat 不得早于本次登录事务开始」来挡住
	// 旧令牌重放。只要 IdP 回了 nonce 却与本次登录不符，无论开关如何一律拒绝。默认 false。
	// 现场触发条件是 IdP 在授权请求里收到 nonce 却不持久化（例：某些 Dex 分支的 AuthRequest
	// 没有 nonce 字段，其自定义登录页还会把 nonce 从 back 参数里丢掉），表现为单点登录每次
	// 都在「id token nonce 不匹配」上失败。这是拿一次性随机数绑定换兼容性，必须同时保留
	// HTTPS 入口与短寿命登录事务，且不要把开关写进公网部署。
	OIDCAllowMissingNonce bool `mapstructure:"oidc_allow_missing_nonce"`
}

// LoadOptions controls a single Load call.
type LoadOptions struct {
	ConfigFile string         // explicit --config path
	Overrides  map[string]any // CLI values, highest precedence
	NoEnv      bool           // skip environment merging (test isolation)
	CLI        bool           // 终端直用面（chat/scan）：默认读 cli.yaml，缺失回退 config.yaml
}

// DefaultConfigFile returns the default config path (~/.aegisops/config.yaml).
func DefaultConfigFile() (string, error) {
	return expandHome("~/.aegisops/config.yaml")
}

// DefaultCLIConfigFile 返回终端直用配置的默认路径（~/.aegisops/cli.yaml，D-21）。
// 它与平台静态 config.yaml 是两份独立文件：由 `config init --cli` 生成，只有
// aopsctl chat / scan 读取，server 既不读取也不回写。
func DefaultCLIConfigFile() (string, error) {
	return expandHome("~/.aegisops/cli.yaml")
}

// ResolveConfigFile 解析实际生效的配置文件路径（显式 --config 优先）。终端直用面
// 先取 cli.yaml，缺失时回退旧 config.yaml 以兼容存量部署；都没有时返回空串，
// 表示只用默认值与环境变量。
func ResolveConfigFile(explicit string, cli bool) (string, error) {
	if explicit != "" {
		return expandHome(explicit)
	}
	if cli {
		cliPath, err := DefaultCLIConfigFile()
		if err != nil {
			return "", err
		}
		if fileExists(cliPath) {
			return cliPath, nil
		}
	}
	def, err := DefaultConfigFile()
	if err != nil {
		return "", err
	}
	if fileExists(def) {
		return def, nil
	}
	return "", nil
}

// Load merges defaults, file, environment and overrides in that order.
func Load(opts LoadOptions) (*Config, error) {
	v := viper.New()
	v.SetConfigType("yaml")
	setDefaults(v)

	if !opts.NoEnv {
		v.SetEnvPrefix("AEGISOPS")
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		v.AutomaticEnv()
	}

	path, err := ResolveConfigFile(opts.ConfigFile, opts.CLI)
	if err != nil {
		return nil, err
	}
	if path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	}

	for key, val := range opts.Overrides {
		v.Set(key, val)
	}

	var cfg Config
	if err := v.Unmarshal(&cfg, viper.DecodeHook(mapstructure.StringToTimeDurationHookFunc())); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := expandHomePaths(&cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("kubernetes.timeout", 30*time.Second)
	v.SetDefault("kubernetes.qps", float32(20))
	v.SetDefault("kubernetes.burst", 40)

	v.SetDefault("llm.enabled", true)
	v.SetDefault("llm.endpoint", "http://localhost:8000/v1")
	v.SetDefault("llm.api_format", ModelAPIChatCompletions)
	v.SetDefault("llm.api_key", "")
	v.SetDefault("llm.model", "qwen-plus")
	v.SetDefault("llm.temperature", 0.1)
	v.SetDefault("llm.max_tokens", 4096)
	v.SetDefault("llm.max_input_tokens", 8192)
	v.SetDefault("llm.max_total_tokens", 32768)
	v.SetDefault("llm.max_findings", 30)
	v.SetDefault("llm.timeout", 120*time.Second)
	v.SetDefault("llm.stream", true)

	v.SetDefault("scan.concurrency", 8)
	v.SetDefault("scan.phase2_concurrency", 4)

	v.SetDefault("scan.collect_logs", true)
	v.SetDefault("scan.collect_previous_logs", true)
	v.SetDefault("scan.collect_events", true)
	v.SetDefault("scan.max_log_lines", 500)
	v.SetDefault("scan.max_log_bytes", 64*1024)
	v.SetDefault("scan.max_log_line_bytes", 1024)
	v.SetDefault("scan.pod_logs_timeout", 30*time.Second)
	v.SetDefault("scan.timeout", 5*time.Minute)

	v.SetDefault("report.directory", "./reports")
	v.SetDefault("report.format", "markdown")

	v.SetDefault("agent.max_iterations", 100)
	v.SetDefault("agent.max_tool_calls", 30)
	v.SetDefault("agent.timeout", 5*time.Minute)
	v.SetDefault("agent.closing_window", time.Minute)
	v.SetDefault("agent.tool_calling", "native")
	v.SetDefault("agent.approval_mode", "strict")
	v.SetDefault("agent.require_approval", true)
	v.SetDefault("agent.skip_permissions", false)
	v.SetDefault("agent.result_max_bytes", 8*1024)
	v.SetDefault("agent.turn_max_bytes", 32*1024)
	v.SetDefault("agent.cmd_max_bytes", 64*1024)
	v.SetDefault("agent.history_turns", 20)
	v.SetDefault("agent.context_window", 65536)
	v.SetDefault("agent.session_dir", "~/.aegisops/sessions")
	v.SetDefault("agent.audit_dir", "~/.aegisops/audit")
	v.SetDefault("agent.session_max_bytes", defaultSessionMaxBytes())
	v.SetDefault("agent.audit_file_copy", true)

	// Phase 3 resource creation (RESOURCE_CREATE_DESIGN.md / DEVELOPMENT_PLAN_三期.md).
	v.SetDefault("agent.create.enabled", true)
	v.SetDefault("agent.create.deny_kinds", []string{})
	v.SetDefault("agent.create.allow_kinds", []string{})
	v.SetDefault("agent.create.cluster_kinds", []string{})
	v.SetDefault("agent.create.max_objects_per_call", 3)
	v.SetDefault("agent.create.max_manifest_bytes", 8*1024)
	v.SetDefault("agent.secret.access", "read_on_demand")
	v.SetDefault("agent.secret.read_approval", SecretReadApprovalAlways)
	v.SetDefault("agent.runtime_concurrency", 4)
	v.SetDefault("agent.exec_pod.timeout_seconds", 15)
	v.SetDefault("agent.exec_pod.max_timeout_seconds", 30)
	v.SetDefault("agent.exec_pod.max_output_bytes", 65536)
	v.SetDefault("agent.exec_pod.max_concurrent_per_instance", 8)
	v.SetDefault("agent.exec_pod.max_concurrent_per_user", 2)
	// 基础对话额度（V4.1.0 步骤 2）：按用户分别计量，0 表示该维度不限制。
	v.SetDefault("agent.usage.enabled", false)
	v.SetDefault("agent.usage.requests_per_minute", 20)
	v.SetDefault("agent.usage.concurrent_turns", 3)
	v.SetDefault("agent.usage.token_budget_per_day", 2_000_000)

	v.SetDefault("webui.addr", "127.0.0.1:8081")

	v.SetDefault("mcp.enabled", false)

	// 四期平台静态启动基线（P6.12）。
	v.SetDefault("platform.self_service_enabled", true)
	v.SetDefault("platform.server.addr", ":8080")
	v.SetDefault("platform.server.static_enabled", true)
	v.SetDefault("platform.server.tls.enabled", false)
	v.SetDefault("platform.server.tls.cert_file", "")
	v.SetDefault("platform.server.tls.key_file", "")
	v.SetDefault("platform.store.driver", StoreDriverSQLite)
	v.SetDefault("platform.store.sqlite_path", "~/.aegisops/aegisops.db")
	v.SetDefault("platform.store.dsn", "")
	// 二进制对象后端（P8.1 / D-32）：默认 db，未配置的环境升级即无感。每个键都必须
	// 有默认值，viper 才能在 Unmarshal 时合并只来自环境变量（Secret）注入的取值。
	v.SetDefault("platform.blobs.driver", BlobDriverDB)
	v.SetDefault("platform.blobs.prefix", "aegisops")
	v.SetDefault("platform.blobs.dir", "")
	// tmp_dir 留空时由 objectstore 取 os.TempDir()（方案 15 §14）：装配层决定回落值，
	// 配置面不猜，避免 validate 在有无临时卷的不同环境下结论不一致。
	v.SetDefault("platform.blobs.tmp_dir", "")
	v.SetDefault("platform.blobs.endpoint", "")
	v.SetDefault("platform.blobs.region", "us-east-1")
	v.SetDefault("platform.blobs.use_tls", false)
	v.SetDefault("platform.blobs.path_style", true)
	v.SetDefault("platform.blobs.bucket", "aegisops")
	v.SetDefault("platform.blobs.access_key", "")
	v.SetDefault("platform.blobs.secret_key", "")
	v.SetDefault("platform.blobs.create_bucket", true)
	v.SetDefault("platform.blobs.presign_ttl", 15*time.Minute)
	v.SetDefault("platform.blobs.max_object_size", "32MiB")
	v.SetDefault("platform.blobs.session_data", false)
	v.SetDefault("platform.blobs.gc_grace_period", 168*time.Hour)
	v.SetDefault("platform.server.public_url", "")
	v.SetDefault("platform.server.allow_loopback_http", false)
	v.SetDefault("platform.auth.allow_quickstart_http", false)
	v.SetDefault("platform.auth.admin_username", "admin")
	v.SetDefault("platform.auth.token_ttl", 24*time.Hour)
	v.SetDefault("platform.auth.session_store", "memory")
	// 企业 IdP 根 CA 文件路径：留空即用系统信任链，不追加任何自定义信任。
	v.SetDefault("platform.auth.oidc_ca_file", "")
	v.SetDefault("platform.auth.oidc_disable_pkce", false)
	v.SetDefault("platform.auth.oidc_allow_missing_nonce", false)
	// 执行通道默认开启（D-33）：关闭是给无 shell 镜像变体的现场用的。
	v.SetDefault("platform.exec.shell_enabled", true)
	// 内部服务面默认关闭：单机/终端直用没有组件要连它，开着只是多一个监听端口。
	v.SetDefault("platform.internal.enabled", false)
	v.SetDefault("platform.internal.addr", ":9443")
	v.SetDefault("platform.internal.state_dir", "")
	v.SetDefault("platform.internal.trust_domain", "aegisops.internal")
	v.SetDefault("platform.internal.instance", "")
	// exec Gateway 默认关闭：它是独立 Deployments 的一部分，只有多组件部署才跑。
	v.SetDefault("platform.gateway.enabled", false)
	v.SetDefault("platform.gateway.addr", ":9444")
	v.SetDefault("platform.gateway.state_dir", "")
	v.SetDefault("platform.gateway.trust_domain", "aegisops.internal")
	v.SetDefault("platform.gateway.instance", "")
	v.SetDefault("platform.gateway.internal_api", "")
	v.SetDefault("platform.gateway.workload_id", "")
}

func expandHome(path string) (string, error) {
	if path == "" || path == "~" {
		return path, nil
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home: %w", err)
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}

func expandHomePaths(cfg *Config) error {
	kc, err := expandHome(cfg.Kubernetes.Kubeconfig)
	if err != nil {
		return err
	}
	cfg.Kubernetes.Kubeconfig = kc
	dir, err := expandHome(cfg.Report.Directory)
	if err != nil {
		return err
	}
	cfg.Report.Directory = dir
	sessDir, err := expandHome(cfg.Agent.SessionDir)
	if err != nil {
		return err
	}
	cfg.Agent.SessionDir = sessDir
	auditDir, err := expandHome(cfg.Agent.AuditDir)
	if err != nil {
		return err
	}
	cfg.Agent.AuditDir = auditDir
	sqlitePath, err := expandHome(cfg.Platform.Store.SQLitePath)
	if err != nil {
		return err
	}
	cfg.Platform.Store.SQLitePath = sqlitePath
	blobsDir, err := expandHome(cfg.Platform.Blobs.Dir)
	if err != nil {
		return err
	}
	cfg.Platform.Blobs.Dir = blobsDir
	certFile, err := expandHome(cfg.Platform.Server.TLS.CertFile)
	if err != nil {
		return err
	}
	cfg.Platform.Server.TLS.CertFile = certFile
	keyFile, err := expandHome(cfg.Platform.Server.TLS.KeyFile)
	if err != nil {
		return err
	}
	cfg.Platform.Server.TLS.KeyFile = keyFile
	stateDir, err := expandHome(cfg.Platform.Internal.StateDir)
	if err != nil {
		return err
	}
	cfg.Platform.Internal.StateDir = stateDir
	gatewayDir, err := expandHome(cfg.Platform.Gateway.StateDir)
	if err != nil {
		return err
	}
	cfg.Platform.Gateway.StateDir = gatewayDir
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Validate checks configuration invariants.
func (c *Config) Validate() error {
	if c.Kubernetes.Timeout <= 0 {
		return fmt.Errorf("kubernetes.timeout must be > 0")
	}
	if c.Kubernetes.QPS <= 0 {
		return fmt.Errorf("kubernetes.qps must be > 0")
	}
	if c.Kubernetes.Burst <= 0 {
		return fmt.Errorf("kubernetes.burst must be > 0")
	}
	if c.Scan.Timeout <= 0 {
		return fmt.Errorf("scan.timeout must be > 0")
	}
	if c.Scan.Concurrency <= 0 {
		return fmt.Errorf("scan.concurrency must be > 0")
	}
	if c.Scan.Phase2Concurrency <= 0 {
		return fmt.Errorf("scan.phase2_concurrency must be > 0")
	}
	if c.Scan.MaxLogLines <= 0 {
		return fmt.Errorf("scan.max_log_lines must be > 0")
	}
	if c.Scan.MaxLogBytes <= 0 {
		return fmt.Errorf("scan.max_log_bytes must be > 0")
	}
	if c.Scan.MaxLogLineBytes <= 0 {
		return fmt.Errorf("scan.max_log_line_bytes must be > 0")
	}
	if c.Scan.PodLogsTimeout <= 0 {
		return fmt.Errorf("scan.pod_logs_timeout must be > 0")
	}
	if err := ValidateModelProfiles(c.LLM.ModelProfiles); err != nil {
		return err
	}
	if c.LLM.Enabled {
		if c.LLM.APIFormat != "" && c.LLM.APIFormat != ModelAPIChatCompletions {
			return fmt.Errorf("unsupported llm.api_format")
		}
		if err := ValidateChatModels(c.LLM.ChatModels); err != nil {
			return err
		}
		u, err := url.Parse(c.LLM.Endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("llm.endpoint must be a valid http(s) URL")
		}
		if c.LLM.Model == "" {
			return fmt.Errorf("llm.model must not be empty")
		}
		if c.LLM.Temperature < 0 || c.LLM.Temperature > 2 {
			return fmt.Errorf("llm.temperature must be in [0,2]")
		}
		if c.LLM.MaxTokens <= 0 || c.LLM.MaxInputTokens <= 0 || c.LLM.MaxTotalTokens <= 0 {
			return fmt.Errorf("llm token limits must be > 0")
		}
		if c.LLM.MaxFindings <= 0 {
			return fmt.Errorf("llm.max_findings must be > 0")
		}
		if c.LLM.Timeout <= 0 {
			return fmt.Errorf("llm.timeout must be > 0")
		}
	}
	if c.Report.Directory == "" {
		return fmt.Errorf("report.directory must not be empty")
	}
	switch c.Report.Format {
	case "markdown", "json", "yaml":
	default:
		return fmt.Errorf("report.format must be one of markdown, json, yaml")
	}
	if c.Agent.MaxIterations <= 0 {
		return fmt.Errorf("agent.max_iterations must be > 0")
	}
	if c.Agent.MaxToolCalls <= 0 {
		return fmt.Errorf("agent.max_tool_calls must be > 0")
	}
	if n := c.Agent.RuntimeConcurrency; n != 0 && (n < 2 || n > 64) {
		return fmt.Errorf("agent.runtime_concurrency must be between 2 and 64")
	}
	if c.Agent.Timeout <= 0 {
		return fmt.Errorf("agent.timeout must be > 0")
	}
	if c.Agent.ClosingWindow < 0 {
		return fmt.Errorf("agent.closing_window must not be negative")
	}
	switch c.Agent.ToolCalling {
	case "native", "shim", "auto":
	default:
		return fmt.Errorf("agent.tool_calling must be one of native, shim, auto")
	}
	switch c.Agent.ApprovalMode {
	case "strict", "smart":
	default:
		return fmt.Errorf("agent.approval_mode must be one of strict, smart")
	}
	if c.Agent.ResultMaxBytes <= 0 || c.Agent.TurnMaxBytes <= 0 || c.Agent.CmdMaxBytes <= 0 {
		return fmt.Errorf("agent result/turn/cmd max bytes must be > 0")
	}
	if c.Agent.HistoryTurns <= 0 {
		return fmt.Errorf("agent.history_turns must be > 0")
	}
	if c.Agent.ContextWindow < 8192 || c.Agent.ContextWindow > 4194304 || c.Agent.ContextWindow <= c.LLM.MaxTokens {
		return fmt.Errorf("agent.context_window must be between 8192 and 4194304 and larger than llm.max_tokens")
	}
	if c.Agent.SessionMaxBytes < 0 {
		return fmt.Errorf("agent.session_max_bytes must be > 0 (omit it or set %s to keep the default)", defaultSessionMaxBytesText)
	}
	if c.Agent.SessionDir == "" || c.Agent.AuditDir == "" {
		return fmt.Errorf("agent.session_dir and agent.audit_dir must not be empty")
	}
	// Phase 3: creation limits (D-10 object/byte caps are configurable but bounded).
	if c.Agent.Create.MaxObjectsPerCall <= 0 || c.Agent.Create.MaxObjectsPerCall > 10 {
		return fmt.Errorf("agent.create.max_objects_per_call must be between 1 and 10")
	}
	if c.Agent.Create.MaxManifestBytes < 1024 || c.Agent.Create.MaxManifestBytes > 1024*1024 {
		return fmt.Errorf("agent.create.max_manifest_bytes must be between 1KiB and 1MiB")
	}
	if err := validateSecretAccess(c.Agent.Secret.Access); err != nil {
		return err
	}
	e := c.Agent.ExecPod
	if e.TimeoutSeconds < 1 || e.TimeoutSeconds > e.MaxTimeoutSeconds || e.MaxTimeoutSeconds > 30 || e.MaxOutputBytes < 1024 || e.MaxOutputBytes > 65536 || e.MaxConcurrentPerInstance < 1 || e.MaxConcurrentPerInstance > 8 || e.MaxConcurrentPerUser < 1 || e.MaxConcurrentPerUser > 2 || e.MaxConcurrentPerUser > e.MaxConcurrentPerInstance {
		return fmt.Errorf("agent.exec_pod: invalid timeout, output or concurrency limits")
	}
	if err := validateSecretReadApproval(c.Agent.Secret.Access, c.Agent.Secret.ReadApproval); err != nil {
		return err
	}
	u := c.Agent.Usage
	if u.RequestsPerMinute < 0 || u.ConcurrentTurns < 0 || u.TokenBudgetPerDay < 0 {
		return fmt.Errorf("agent.usage: requests_per_minute, concurrent_turns and token_budget_per_day must be >= 0 (0 disables that dimension)")
	}
	if c.WebUI.Addr == "" {
		return fmt.Errorf("webui.addr must not be empty")
	}
	if err := c.Platform.Validate(); err != nil {
		return err
	}
	return nil
}

// Validate 校验平台静态启动基线（P6.12/P6.1）：监听地址、TLS 成对、
// 存储驱动与连接参数、管理员账号、会话 Token 时长与存储。
func (p PlatformConfig) Validate() error {
	if strings.TrimSpace(p.Server.Addr) == "" {
		return fmt.Errorf("platform.server.addr must not be empty")
	}
	if p.Server.TLS.Enabled {
		if strings.TrimSpace(p.Server.TLS.CertFile) == "" || strings.TrimSpace(p.Server.TLS.KeyFile) == "" {
			return fmt.Errorf("platform.server.tls requires both cert_file and key_file")
		}
	}
	switch p.Store.Driver {
	case "", StoreDriverSQLite:
		if strings.TrimSpace(p.Store.SQLitePath) == "" {
			return fmt.Errorf("platform.store.sqlite_path must not be empty")
		}
	case StoreDriverMySQL:
		if err := validateMySQLDSN(p.Store.DSN); err != nil {
			return err
		}
	default:
		return fmt.Errorf("platform.store.driver must be %s or %s", StoreDriverSQLite, StoreDriverMySQL)
	}
	if strings.TrimSpace(p.Auth.AdminUsername) == "" {
		return fmt.Errorf("platform.auth.admin_username must not be empty")
	}
	if p.Auth.TokenTTL <= 0 {
		return fmt.Errorf("platform.auth.token_ttl must be > 0")
	}
	switch p.Auth.SessionStore {
	case "", "memory":
	default:
		return fmt.Errorf("platform.auth.session_store must be memory (persistent store not supported this phase)")
	}
	if p.Internal.Enabled {
		if strings.TrimSpace(p.Internal.Addr) == "" {
			return fmt.Errorf("platform.internal.addr must not be empty when platform.internal.enabled is true")
		}
		if strings.TrimSpace(p.Internal.StateDir) == "" {
			return fmt.Errorf("platform.internal.state_dir must not be empty when platform.internal.enabled is true (it must be a persistent volume: it holds the internal CA bundle and listener certificate)")
		}
		if !validWorkloadName(p.Internal.TrustDomain) {
			return fmt.Errorf("platform.internal.trust_domain must be a lowercase DNS-like token (letters, digits, dot, hyphen)")
		}
		if instance := strings.TrimSpace(p.Internal.Instance); instance != "" && !validWorkloadName(instance) {
			return fmt.Errorf("platform.internal.instance must be a token (letters, digits, dot, hyphen, underscore)")
		}
		if len(p.Internal.Names) > 16 {
			return fmt.Errorf("platform.internal.names must list at most 16 host names")
		}
		for _, name := range p.Internal.Names {
			if !validWorkloadName(name) {
				return fmt.Errorf("platform.internal.names contains an invalid host name %q", name)
			}
		}
		if len(p.Internal.Gateways) > 16 {
			return fmt.Errorf("platform.internal.gateways must list at most 16 Gateway replicas")
		}
		gateways := make(map[string]bool, len(p.Internal.Gateways))
		for i, peer := range p.Internal.Gateways {
			instance := strings.TrimSpace(peer.Instance)
			if !validWorkloadName(instance) {
				return fmt.Errorf("platform.internal.gateways[%d].instance must be the Gateway replica instance token", i)
			}
			if gateways[instance] {
				return fmt.Errorf("platform.internal.gateways lists instance %q twice; each replica must be acknowledged independently", instance)
			}
			gateways[instance] = true
			endpoint, err := url.Parse(strings.TrimSpace(peer.Endpoint))
			if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
				return fmt.Errorf("platform.internal.gateways[%d].endpoint must be the https origin of that Gateway replica", i)
			}
		}
	}
	if p.Gateway.Enabled {
		if strings.TrimSpace(p.Gateway.Addr) == "" {
			return fmt.Errorf("platform.gateway.addr must not be empty when platform.gateway.enabled is true")
		}
		if strings.TrimSpace(p.Gateway.StateDir) == "" {
			return fmt.Errorf("platform.gateway.state_dir must not be empty when platform.gateway.enabled is true (it holds the enrolled client certificate and the listener certificate)")
		}
		if !validWorkloadName(p.Gateway.TrustDomain) {
			return fmt.Errorf("platform.gateway.trust_domain must be a lowercase DNS-like token (letters, digits, dot, hyphen)")
		}
		if instance := strings.TrimSpace(p.Gateway.Instance); instance != "" && !validWorkloadName(instance) {
			return fmt.Errorf("platform.gateway.instance must be a token (letters, digits, dot, hyphen, underscore)")
		}
		if !validWorkloadName(p.Gateway.WorkloadID) {
			return fmt.Errorf("platform.gateway.workload_id must be the registered workload identifier (a token)")
		}
		endpoint, err := url.Parse(strings.TrimSpace(p.Gateway.InternalAPI))
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return fmt.Errorf("platform.gateway.internal_api must be an https URL of the internal control API")
		}
		if len(p.Gateway.Names) > 16 {
			return fmt.Errorf("platform.gateway.names must list at most 16 host names")
		}
		if p.Gateway.TrustDomain != p.Internal.TrustDomain {
			return fmt.Errorf("platform.gateway.trust_domain must match platform.internal.trust_domain")
		}
		for _, name := range p.Gateway.Names {
			if !validWorkloadName(name) {
				return fmt.Errorf("platform.gateway.names contains an invalid host name %q", name)
			}
			if !containsName(p.Internal.Names, name) {
				return fmt.Errorf("platform.gateway.names contains %q, which the internal control API does not allow in platform.internal.names", name)
			}
		}
	}
	// blob 后端放在最后校验：存储驱动与密钥的错误更靠近「服务起不来」的根因，
	// 先报它们能让现场少绕一圈。
	if err := p.Blobs.Validate(); err != nil {
		return err
	}
	return nil
}

// containsName 用与证书 SAN 比较相同的口径（大小写不敏感、去空白）判断名单。
func containsName(names []string, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	for _, name := range names {
		if strings.ToLower(strings.TrimSpace(name)) == want {
			return true
		}
	}
	return false
}

// validWorkloadName 是内部服务面标识的字符口径：SPIFFE 信任域与实例名都只允许
// 小写字母数字加 . - _，且不得以分隔符开头结尾。放行集合刻意窄于 URL，避免
// 把路径分隔符或百分号带进 spiffe:// 主体。
func validWorkloadName(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || len(value) > 128 {
		return false
	}
	if strings.HasPrefix(value, ".") || strings.HasPrefix(value, "-") || strings.HasPrefix(value, "_") ||
		strings.HasSuffix(value, ".") || strings.HasSuffix(value, "-") || strings.HasSuffix(value, "_") {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// validateMySQLDSN 校验 MySQL 连接串：非空且参数段带 parseTime=true。
// go-sql-driver 的 DSN 不是 URL，不能整体交给 url.Parse；这里只按驱动
// 约定切出 "/" 之后的参数段做键值校验，避免把口令当路径误解析。
func validateMySQLDSN(dsn string) error {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return fmt.Errorf("platform.store.dsn must not be empty when platform.store.driver is %s", StoreDriverMySQL)
	}
	idx := strings.LastIndex(dsn, "/")
	if idx < 0 {
		return fmt.Errorf("platform.store.dsn must include a database name (user:pass@tcp(host:port)/dbname)")
	}
	dbName, params, hasParams := strings.Cut(dsn[idx+1:], "?")
	if strings.TrimSpace(dbName) == "" {
		return fmt.Errorf("platform.store.dsn must include a database name (user:pass@tcp(host:port)/dbname)")
	}
	if !hasParams {
		return fmt.Errorf("platform.store.dsn must set parseTime=true (got no query parameters)")
	}
	for _, pair := range strings.Split(params, "&") {
		k, v, _ := strings.Cut(pair, "=")
		if !strings.EqualFold(strings.TrimSpace(k), "parseTime") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1":
			return nil
		}
	}
	return fmt.Errorf("platform.store.dsn must set parseTime=true")
}

// validateSecretAccess enforces the Secret access gate. The broad "read_write"
// name is rejected: diagnostic reads must stay key-scoped and approval-gated.
func validateSecretAccess(access string) error {
	switch access {
	case "", "off", "create_only", "read_on_demand":
		return nil
	case "read_write":
		return fmt.Errorf("agent.secret.access=read_write is not supported: use read_on_demand for approval-gated per-key reads")
	default:
		return fmt.Errorf("agent.secret.access must be one of off, create_only, read_on_demand")
	}
}

// validateSecretReadApproval 校验新增的读取审批模式（方案 24 §4.1）。
// 缺省/旧配置保持 always；非法值启动失败；off/create_only 搭配 auto 是矛盾
// 配置，必须在启动期报错，而不是静默保留一个不会生效的"授权"。
func validateSecretReadApproval(access, readApproval string) error {
	switch strings.ToLower(strings.TrimSpace(readApproval)) {
	case "", SecretReadApprovalAlways:
		return nil
	case SecretReadApprovalAuto:
		if !strings.EqualFold(strings.TrimSpace(access), "read_on_demand") {
			return fmt.Errorf("agent.secret.read_approval=auto requires agent.secret.access=read_on_demand")
		}
		return nil
	default:
		return fmt.Errorf("agent.secret.read_approval must be one of always, auto")
	}
}
