package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlplane"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/server"
	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/sessionapi"
	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/web"
)

// newServerCmd 启动平台 HTTP 服务：健康探针、平台 API、会话 API，以及（形态 A）
// 内嵌前端产物。一期 1.2 的最小服务集合保持不变。
func newServerCmd(deps Dependencies) *cobra.Command {
	var addr, dbPath string
	var skipMigrations bool
	var chatRuntime bool
	cmd := &cobra.Command{
		Use:   "server",
		Short: "Start the platform HTTP server (API + embedded web UI)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := slog.Default()
			cfg, err := deps.LoadConfig(loadOptionsFromFlags(cmd, false))
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			listenAddr := cfg.Platform.Server.Addr
			if cmd.Flags().Changed("addr") {
				listenAddr = addr
			}
			// --db 只覆盖 sqlite 兜底路径；mysql 的连接信息始终来自 platform.store.dsn。
			if cmd.Flags().Changed("db") && !cfg.Platform.Store.IsMySQL() {
				cfg.Platform.Store.SQLitePath = dbPath
			}
			st, target, err := openPlatformStoreContext(cmd.Context(), cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			if err := prepareServerStore(cmd.Context(), st, skipMigrations); err != nil {
				return err
			}
			authSvc := auth.New(st.Users(), st.Roles())
			if err := authSvc.BootstrapWithName(cmd.Context(), cfg.Platform.Auth.AdminUsername, os.Getenv("AEGISOPS_ADMIN_PASSWORD")); err != nil {
				return fmt.Errorf("bootstrap admin: %w", err)
			}
			if builtinID := strings.TrimSpace(os.Getenv("AEGISOPS_BUILTIN_ADMIN_ID")); builtinID != "" {
				if err := authSvc.ProtectLegacyAdministrator(cmd.Context(), builtinID); err != nil {
					return fmt.Errorf("validate AEGISOPS_BUILTIN_ADMIN_ID: %w", err)
				}
			}
			if err := store.GuardLegacyAdmin(cmd.Context(), st, strings.TrimSpace(cfg.Platform.Auth.AdminUsername)); err != nil {
				return fmt.Errorf("guard legacy administrator: %w", err)
			}
			// 四期平台底座：配置中心与系统事件审计由同一 Store 装配（P1.10/P1.11）。
			auditSvc := service.NewAuditService(st)
			// P3.1-P3.9：凭据加密密钥只从环境变量读取（P6.12 约定），
			// 集群与配置中心共用同一 cipher。未配置 AEGISOPS_ENC_KEY 时：
			// 集群端点返回 501；配置中心包含敏感键的写入整批拒绝（501），
			// 非敏感配置仍可正常读写，其余平台能力不受影响。
			var clusterSvc *cluster.Service
			var platformCipher *cluster.Cipher
			var providerCipher auth.ProviderCipher
			var settingsOpts []settings.Option
			if cipher, err := cluster.NewCipherFromEnv(); err == nil {
				platformCipher = cipher
				providerCipher = cipher
				settingsOpts = append(settingsOpts, settings.WithCipher(cipher))
				clusterSvc = cluster.New(st.Clusters(), st.Credentials(), cipher,
					cluster.WithAudit(func(ctx context.Context, e store.AuditEvent) error {
						return auditSvc.Record(ctx, e)
					}))
			} else {
				logger.Warn("cluster endpoints disabled; settings sensitive keys will be rejected",
					"reason", err.Error())
			}
			settingsSvc := settings.New(st, settingsOpts...)
			if err := settingsSvc.MigrateModels(cmd.Context(), cfg); err != nil {
				return fmt.Errorf("迁移模型配置: %w", err)
			}
			// P3.5：Skill 平台装配——先写内置种子，再从 Store 重建内存 registry。
			skillPlat := service.NewSkillPlatform(st.Skills())
			if err := skillPlat.SeedBuiltins(cmd.Context()); err != nil {
				return fmt.Errorf("seed skills: %w", err)
			}
			if err := skillPlat.Reload(cmd.Context()); err != nil {
				return fmt.Errorf("reload skills: %w", err)
			}
			// P3.11：授权面（AuthzGrant / ApiToken）由同一 Store 装配。
			authzSvc := authz.New(st)
			// Chat 会话与平台 API 使用同一认证服务和 Store；会话归属由
			// sessionapi.AuthenticatedHandler 统一校验。
			chat := service.NewChatWithStoreAndConfig(cfg, st)
			diagnosticMemories := service.NewDiagnosticMemories(st, authzSvc)
			service.BindDiagnosticMemories(chat, diagnosticMemories)
			if binder, ok := chat.(service.SkillPlatformBinder); ok {
				binder.SetSkillPlatform(skillPlat)
			}
			// D-29：每轮对话现取生效配置——配置中心是动态键的唯一权威源，
			// env 只作只读覆盖且优先级最高；解析失败时 Chat 直接报错，不回落静态配置。
			if binder, ok := chat.(service.RuntimeConfigBinder); ok {
				binder.SetRuntimeConfigResolver(func(ctx context.Context) (*config.Config, error) {
					return settingsSvc.ChatRuntimeConfig(ctx, cfg)
				})
			}
			// P8.5：对象存储按两段式装配（构造期非法拒启 / 就绪期不可达降级启动），
			// 扫描服务在装配期拿到归档写入器。driver=off 时不注入归档器：归档整体没开，
			// 让流水线静默走完比每次扫描刷一条 WARN 更诚实。
			scanSvc := deps.NewScan()
			blobGW, err := newBlobGateway(cmd.Context(), cfg, st, logger)
			if err != nil {
				return err
			}
			defer func() { _ = blobGW.Close() }()
			if binder, ok := chat.(service.ChatResultStoreBinder); ok && cfg.Platform.Blobs.Enabled() {
				binder.SetResultStore(blobGW)
			}
			if cfg.Platform.Blobs.Enabled() {
				if binder, ok := scanSvc.(service.ReportArchiveBinder); ok {
					binder.SetReportArchive(service.NewReportArchiveWriter(st, blobGW))
				}
			}
			// V5 S1：服务间控制面（内部 mTLS 监听、组件身份签发、执行声明与许可路由）。
			// 只在 platform.internal.enabled 显式打开时装配，默认形态不额外监听端口。
			// 内部面的监听证书由进程内 CA 自签（CA 私钥加密存于数据库），因此这里不读
			// 安装期证书文件；打开后缺少加密密钥或凭据版本源即配置错误，直接拒启，
			// 不允许内部面半装配到运行期才失败。
			runCtx, stopRun := context.WithCancel(cmd.Context())
			defer stopRun()
			var internalPlane *controlplane.Plane
			var internalPlaneErr <-chan error
			if cfg.Platform.Internal.Enabled {
				if platformCipher == nil || clusterSvc == nil {
					return fmt.Errorf("platform.internal.enabled requires AEGISOPS_ENC_KEY: the internal CA and component identities are stored encrypted")
				}
				internalPlane, err = controlplane.New(runCtx, controlplane.Options{
					Config:         cfg.Platform.Internal,
					Store:          st,
					Cipher:         platformCipher,
					Authorizer:     authzSvc,
					Versions:       clusterSvc,
					PodExecDenyOps: cfg.Agent.DenyOps,
					CreateConfig:   cfg.Agent.Create,
					SecretAccess:   cfg.Agent.Secret.Access,
					Logger:         logger,
				})
				if err != nil {
					return fmt.Errorf("assemble internal control plane: %w", err)
				}
				if cfg.Platform.Blobs.Enabled() {
					if outputs, ok := st.(store.ExecutionOutputStore); ok {
						internalPlane.Handler().SetExecutionOutputStorage(outputs, blobGW)
					}
				}
				failures := make(chan error, 1)
				go func() { failures <- internalPlane.Run(runCtx) }()
				internalPlaneErr = failures
			}
			platformAccess := &service.PlatformAccess{Grants: authzSvc, Clusters: clusterSvc}
			platformAccess.ScanLeases, _ = st.(store.ScanAccessLeaseStore)
			platformAccess.Observe = auditSvc.RecordKubernetesAccess
			platformAccess.VerifySession = func(ctx context.Context, sessionHash, actorID string) error {
				user, role, err := authSvc.RecheckSessionHash(ctx, sessionHash)
				if err != nil || user == nil || role == nil || user.ID != actorID || user.Status != "active" {
					return fmt.Errorf("scan session unavailable")
				}
				return nil
			}
			reports := service.NewReportPlatform(st, blobGW)
			retentionCtx, stopRetention := context.WithCancel(cmd.Context())
			retentionDone := make(chan struct{})
			go func() {
				defer close(retentionDone)
				reports.RunReportRetentionScheduler(retentionCtx, logger)
			}()
			defer func() {
				stopRetention()
				<-retentionDone
			}()
			platformHandler := server.NewWithPlatform(scanSvc, authSvc, settingsSvc, auditSvc).
				WithModelProfiles(func(ctx context.Context) (*config.Config, error) {
					return settingsSvc.LoadRuntimeConfig(ctx, cfg)
				}).
				WithModelChecks(func(ctx context.Context) (*config.Config, error) {
					return settingsSvc.LoadRuntimeConfig(ctx, cfg)
				}).
				WithPlatformAccess(platformAccess).
				WithClusters(clusterSvc).
				WithAccessCatalog(service.NewAccessCatalog(st)).
				WithAccessRequests(service.NewAccessRequests(st)).
				WithSelfServiceEnabled(cfg.Platform.SelfServiceEnabled).
				WithSkills(skillPlat).
				WithAuthz(authzSvc).
				WithDiagnosticMemories(diagnosticMemories).
				WithReports(reports).
				WithStorage(blobGW).
				// P4.7：审计中心只读查询面，与写入口共用同一 Store。
				WithAuditQuery(service.NewAuditQueryService(st)).
				// P8.13：页面发起体检的连接/模型基线。配置中心是动态键的权威源（D-29，
				// 口径里 scan 与 chat 同源），解析失败回退静态文件并记 WARN——体检的
				// 规则结论不依赖模型，不该因为模型配置读不出来就整次发起失败。
				WithScanBaseline(func(ctx context.Context) model.ScanOptions {
					base := cfg
					if eff, err := settingsSvc.LoadRuntimeConfig(ctx, cfg); err == nil && eff != nil {
						base = eff
					} else if err != nil {
						logger.Warn("scan baseline: runtime config unavailable, falling back to static config file", "error", err)
					}
					if base.LLM.ScanModel != "" {
						if resolved, _, err := service.ResolveConfiguredModel(base, base.LLM.ScanModel); err == nil {
							base = resolved
						} else {
							options := scanOptionsFromConfig(base)
							options.LLM.Enabled = false
							return options
						}
					}
					options := scanOptionsFromConfig(base)
					options.LLM.Enabled = options.LLM.Enabled && base.LLM.ScanModel != ""
					return options
				}).
				WithReadiness(func(ctx context.Context) error { return store.IsReady(ctx, st) }).
				Handler()
			// admin 跨用户会话操作（读取/改名/置顶/删除/发消息/审批/取消）统一留痕（U-06）。
			chatAPI := sessionapi.New(chat, cfg.LLM.Model).
				WithAudit(auditSvc.Record).
				WithPlatformAccess(platformAccess).
				// 管理员跨用户列表展示 owner 名称；普通用户列表只含本人，不解析。
				WithOwnerNames(func(ctx context.Context) (map[string]string, error) {
					users, err := st.Users().List(ctx)
					if err != nil {
						return nil, err
					}
					names := make(map[string]string, len(users))
					for _, u := range users {
						name := strings.TrimSpace(u.DisplayName)
						if name == "" {
							name = u.Username
						}
						names[u.ID] = name
					}
					return names, nil
				})
			if internalPlane != nil {
				internalPlane.Handler().SetRuntimeDeltaPublisher(chatAPI.PublishRuntimeDelta)
				chatAPI.WithRemoteSecretReveal(internalPlane.RevealSecret)
				if approvals, ok := st.(interface {
					DecideRunApproval(context.Context, string, string, string, string, uint64) error
				}); ok {
					chatAPI.WithRuntimeApprovals(approvals.DecideRunApproval)
					if inputs, ok := st.(store.CreateInputStore); ok && platformCipher != nil {
						chatAPI.WithRuntimeSecretInput(func(ctx context.Context, sessionID, actor, id, value string, revision uint64) error {
							if value == "" || len(value) > 16<<10 {
								return store.ErrApprovalConflict
							}
							input, err := inputs.ReadCreateInput(ctx, sessionID, actor, id)
							if err != nil {
								return err
							}
							payload, _ := json.Marshal(map[string]string{"executionId": input.ExecutionID, "identity": input.Identity(), "value": value})
							defer clear(payload)
							sealed, err := platformCipher.Encrypt(payload)
							if err != nil {
								return err
							}
							return inputs.SubmitCreateInput(ctx, sessionID, actor, id, revision, sealed)
						})
					}

				}
			}
			if chatRuntime {
				cancelStore, ok := st.(interface {
					CancelRuntimeChatRun(context.Context, string, string) error
				})
				if internalPlane == nil || !ok {
					return fmt.Errorf("--chat-runtime requires the internal control API and durable chat storage")
				}
				chatAPI.WithChatRuntime(cancelStore.CancelRuntimeChatRun)
				chatAPI.SetRuntimeWake(func() { internalPlane.Handler().Notify("runtime") })
			}
			sessionHandler := server.CORS(server.DefaultCORS())(
				server.RequestID(chatAPI.AuthenticatedHandler(authSvc.RecheckToken)),
			)
			staticEnabled := cfg.Platform.Server.StaticEnabled
			if staticEnabled && web.Empty() {
				logger.Warn("embedded front-end assets are missing; static routes will report the build hint",
					"hint", "run npm ci && npm run build in web/ before go build")
			}
			handler := newRootHandler(platformHandler, sessionHandler, server.NewStaticHandler(web.Dist()), staticEnabled)
			// 企业 IdP 常用集群自建 CA，镜像的系统信任链不认（platform.auth.oidc_ca_file，
			// P6 登录网关）。文件读不到就直接起不来：静默回落到系统信任链只会把故障推迟
			// 到用户点「企业登录」的那一刻，而那时只剩一句「enterprise login unavailable」。
			var oidcCAPEM []byte
			if caFile := strings.TrimSpace(cfg.Platform.Auth.OIDCCAFile); caFile != "" {
				if oidcCAPEM, err = os.ReadFile(caFile); err != nil {
					return fmt.Errorf("read platform.auth.oidc_ca_file %s: %w", caFile, err)
				}
			}
			if cfg.Platform.Auth.OIDCDisablePKCE {
				// 关掉 PKCE 是降低安全强度换兼容性，必须在启动日志里留痕，不能让人以为还开着。
				slog.Warn("OIDC PKCE is disabled by platform.auth.oidc_disable_pkce: authorization code requests are sent without code_challenge; only keep this on for an identity provider that mishandles PKCE")
			}
			if cfg.Platform.Auth.OIDCAllowMissingNonce {
				// 容忍 id_token 缺 nonce 同样是降低安全强度换兼容性，启动日志必须留痕。
				slog.Warn("OIDC id_token nonce check is relaxed by platform.auth.oidc_allow_missing_nonce: id tokens without a nonce claim are accepted when issued inside the current login transaction; only keep this on for an identity provider that drops the nonce claim")
			}
			enterprise, err := auth.NewEnterpriseLogin(cmd.Context(), authSvc, st.Settings(), providerCipher, cfg.Platform.Server.PublicURL, oidcCAPEM, cfg.Platform.Auth.OIDCDisablePKCE, cfg.Platform.Auth.OIDCAllowMissingNonce)
			if err != nil {
				return err
			}
			browser, err := server.NewBrowserGateway(authSvc, enterprise, auditSvc, cfg.Platform.Server.PublicURL, cfg.Platform.Server.AllowLoopbackHTTP, cfg.Platform.Auth.AllowQuickstartHTTP)
			if err != nil {
				return err
			}
			handler = server.RequestID(browser.Handler(handler))
			tls := cfg.Platform.Server.TLS
			srv := &http.Server{
				Addr:              listenAddr,
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}
			logger.Info("aopsctl server listening",
				"addr", listenAddr, "store", target, "static_enabled", staticEnabled, "tls", tls.Enabled)
			errCh := make(chan error, 1)
			go func() {
				if tls.Enabled {
					errCh <- srv.ListenAndServeTLS(tls.CertFile, tls.KeyFile)
					return
				}
				errCh <- srv.ListenAndServe()
			}()
			select {
			case <-cmd.Context().Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				// 内部面先停监听，避免对外 API 关闭后仍接受组件请求。
				if internalPlane != nil {
					_ = internalPlane.Shutdown(shutdownCtx)
				}
				_ = srv.Shutdown(shutdownCtx)
				return nil
			case err := <-internalPlaneErr:
				return fmt.Errorf("internal control plane stopped: %w", err)
			case err := <-errCh:
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			}
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "listen address override (default from config platform.server.addr, e.g. :8080)")
	cmd.Flags().StringVar(&dbPath, "db", "", "SQLite database path override (sqlite driver only; first start reads AEGISOPS_ADMIN_PASSWORD)")
	cmd.Flags().BoolVar(&skipMigrations, "skip-migrations", false, "Check database readiness without applying migrations (run aopsctl db migrate before starting)")
	cmd.Flags().BoolVar(&chatRuntime, "chat-runtime", false, "Enable V5 Agent Runtime conversations (disabled: history only; no local execution fallback)")
	return cmd
}

// prepareServerStore keeps automatic initialization for direct local starts while
// allowing deployment jobs to own migrations and server Pods to only check them.
func prepareServerStore(ctx context.Context, st store.Store, skipMigrations bool) error {
	if skipMigrations {
		if err := store.IsReady(ctx, st); err != nil {
			return fmt.Errorf("database is not ready with --skip-migrations (run aopsctl db migrate first): %w", err)
		}
		return nil
	}
	if err := st.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate store: %w", err)
	}
	return store.IsReady(ctx, st)
}

// newRootHandler 组装顶层路由（P6.11 / D-26）：
//   - /api/v1/sessions* → 会话 API；
//   - 其余 /api/v1/* 与探针端点 → 平台 API（未登记路径统一 JSON 错误体）；
//   - 其余路径 → 内嵌前端（含 SPA history fallback）；静态关闭时回 JSON 404，
//     保证 API 消费方永远不会收到 HTML。
//
// staticHandler 由调用方注入（内嵌产物或测试替身），路由分派与产物来源解耦。
func newRootHandler(platformHandler, sessionHandler, staticHandler http.Handler, staticEnabled bool) http.Handler {
	notFound := server.CORS(server.DefaultCORS())(server.RequestID(server.NewNotFoundHandler()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/sessions" || strings.HasPrefix(r.URL.Path, "/api/v1/sessions/"):
			sessionHandler.ServeHTTP(w, r)
		case r.URL.Path == "/api/v1" || strings.HasPrefix(r.URL.Path, "/api/v1/"):
			platformHandler.ServeHTTP(w, r)
		case r.URL.Path == "/healthz" || r.URL.Path == "/readyz" || r.URL.Path == "/version":
			platformHandler.ServeHTTP(w, r)
		case staticEnabled:
			staticHandler.ServeHTTP(w, r)
		default:
			notFound.ServeHTTP(w, r)
		}
	})
}
