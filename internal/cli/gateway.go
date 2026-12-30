package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/config"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"github.com/k8s-ai/k8s-ai/internal/gatewayplane"
	"github.com/k8s-ai/k8s-ai/internal/gatewayresolver"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// newGatewayCmd 启动 V5 exec Gateway 进程。它不是终端用法：Gateway 是独立
// Deployment，是唯一持有并解密目标集群凭据的组件，因此需要自己的进程入口
// （与 server 同构：读配置、连库、装配、阻塞运行、优雅退出）。
//
// 证书不在安装期预置：本进程先用一次性 bootstrap token 换取客户端身份，再用
// 该身份申请监听证书；CA 私钥只留在 API 进程，这里拿不到也签不了。
func newGatewayCmd(deps Dependencies) *cobra.Command {
	var addr, dbPath string
	var skipMigrations bool
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Start the V5 exec Gateway service process",
		Long: "Start the V5 exec Gateway process. It terminates worker mTLS for controlled\n" +
			"pods/exec, consumes the API revocation stream and is the only process that\n" +
			"holds target cluster credentials. Requires platform.gateway.enabled, the\n" +
			"AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN environment variable and the same\n" +
			"AEGISOPS_ENC_KEY as the API.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			logger := slog.Default()
			cfg, err := deps.LoadConfig(loadOptionsFromFlags(cmd, false))
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			gateway := cfg.Platform.Gateway
			if !gateway.Enabled {
				return errors.New("platform.gateway.enabled is false: there is no exec Gateway to start")
			}
			if cmd.Flags().Changed("addr") {
				gateway.Addr = addr
			}
			if cmd.Flags().Changed("db") && !cfg.Platform.Store.IsMySQL() {
				cfg.Platform.Store.SQLitePath = dbPath
			}
			if err := validateGatewayConfig(gateway, cfg.Platform.Internal); err != nil {
				return err
			}
			if strings.TrimSpace(os.Getenv("AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN")) == "" {
				return errors.New("AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN is required for the first enrollment; the bootstrap token is never read from the config file")
			}
			// 目标集群凭据与工作负载 CA 都以密文存库；没有加密密钥就只能起一个
			// 既解不了凭据也续不了证书的进程，因此这里直接拒启。
			cipher, err := cluster.NewCipherFromEnv()
			if err != nil {
				return fmt.Errorf("exec gateway requires AEGISOPS_ENC_KEY (target credentials and the workload CA are stored encrypted): %w", err)
			}
			st, target, err := openPlatformStoreContext(ctx, cfg)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			if err := prepareServerStore(ctx, st, skipMigrations); err != nil {
				return err
			}
			registry, ok := st.(store.WorkloadIdentityStore)
			if !ok {
				return errors.New("store does not implement workload identity storage")
			}
			// 信任锚只读：Gateway 能验对端，不能签发、轮换或退役 CA。
			trust := controlapi.TrustStore{Settings: st.Settings(), Cipher: cipher}
			bundle, err := trust.TrustBundle(ctx)
			if err != nil {
				return fmt.Errorf("load internal trust bundle: %w", err)
			}
			roots, err := x509.SystemCertPool()
			if err != nil || roots == nil {
				roots = x509.NewCertPool()
			}
			if !roots.AppendCertsFromPEM(bundle) {
				return errors.New("internal trust bundle contains no certificate")
			}
			trustBundle := func(ctx context.Context) ([]byte, error) { return trust.TrustBundle(ctx) }
			enroller := &workloadidentity.Enroller{
				BaseURL:        strings.TrimSuffix(strings.TrimSpace(gateway.InternalAPI), "/"),
				WorkloadID:     strings.TrimSpace(gateway.WorkloadID),
				BootstrapToken: strings.TrimSpace(os.Getenv("AEGISOPS_GATEWAY_BOOTSTRAP_TOKEN")),
				Dir:            strings.TrimSpace(gateway.StateDir),
				Names:          gateway.Names,
				Roots:          roots,
			}
			serverName, err := url.Parse(enroller.BaseURL)
			if err != nil || serverName.Hostname() == "" {
				return errors.New("platform.gateway.internal_api must be an absolute https URL")
			}
			authority := &http.Client{
				Transport: &workloadTransport{enroller: enroller, trust: trust, serverName: serverName.Hostname()},
				Timeout:   10 * time.Second,
			}
			// 工作负载身份的 audience 是 gateway：工具执行器持 gateway 证书来拨号，
			// 而 API 授权主体仍按相同信任域/角色/实例绑定，不因 audience 不同而错判。
			identity := workloadidentity.Authenticator{
				Roots:        roots,
				CurrentRoots: rootsFromTrust(trust),
				Domain:       strings.TrimSpace(gateway.TrustDomain),
				Audience:     "gateway",
				Active:       registry.WorkloadCertificateActive,
			}
			// 目标凭据只在 Gateway 内解密使用；cluster.Service 复用既有加密与
			// 版本计算，不另开一份凭据读取实现。
			execAuthorizer := gatewayresolver.ExecAuthorizer{
				Authority: gatewayresolver.HTTPAuthority{
					Client: authority,
					// 只钉住信任域 + audience/role：API 是多副本 Service，
					// 钉死单个实例名会在下一个副本应答时误拒。
					Endpoint:  enroller.BaseURL,
					Principal: "spiffe://" + strings.TrimSpace(gateway.TrustDomain) + "/api/api",
				},
				Credentials: cluster.New(st.Clusters(), st.Credentials(), cipher),
				Identity:    identity,
				Pods:        gatewayresolver.ClientPodReader{},
			}
			plane, err := gatewayplane.New(ctx, gatewayplane.Options{
				Config:   gateway,
				Enroller: enroller,
				Trust:    trustBundle,
				Store:    st,
				Exec:     execAuthorizer,
				Resource: gatewayresolver.Resolver{Cipher: cipher, Authority: execAuthorizer.Authority, Credentials: execAuthorizer.Credentials, Identity: identity},
				Logger:   logger,
			})
			if err != nil {
				return fmt.Errorf("assemble exec gateway: %w", err)
			}
			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			failures := make(chan error, 1)
			go func() { failures <- plane.Run(runCtx) }()
			logger.Info("aopsctl gateway started", "store", target, "addr", gateway.Addr)
			select {
			case <-ctx.Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				return plane.Shutdown(shutdownCtx)
			case err := <-failures:
				return err
			}
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "", "listen address override (default from config platform.gateway.addr, e.g. :9444)")
	cmd.Flags().StringVar(&dbPath, "db", "", "SQLite database path override (sqlite driver only)")
	cmd.Flags().BoolVar(&skipMigrations, "skip-migrations", false, "Check database readiness without applying migrations (run aopsctl db migrate before starting)")
	return cmd
}

// validateGatewayConfig 在拨号前拒绝自相矛盾的配置：trust domain 必须与内部
// 服务面一致，申请的监听名字必须是 API 白名单的子集，否则证书签发必然被拒，
// 而那时错误只剩一句 403。
func validateGatewayConfig(gateway config.PlatformGatewayConfig, internal config.PlatformInternalConfig) error {
	if strings.TrimSpace(gateway.Addr) == "" || strings.TrimSpace(gateway.StateDir) == "" {
		return errors.New("platform.gateway.addr and platform.gateway.state_dir are required")
	}
	if strings.TrimSpace(gateway.TrustDomain) == "" || strings.TrimSpace(gateway.InternalAPI) == "" || strings.TrimSpace(gateway.WorkloadID) == "" {
		return errors.New("platform.gateway.trust_domain, internal_api and workload_id are required")
	}
	if len(gateway.Names) == 0 {
		return errors.New("platform.gateway.names must list at least one listener name (for example the Gateway Service DNS name)")
	}
	if domain := strings.TrimSpace(internal.TrustDomain); domain != "" && domain != strings.TrimSpace(gateway.TrustDomain) {
		return fmt.Errorf("platform.gateway.trust_domain %q must equal platform.internal.trust_domain %q", gateway.TrustDomain, domain)
	}
	if len(internal.Names) > 0 {
		allowed := make(map[string]bool, len(internal.Names))
		for _, name := range internal.Names {
			allowed[strings.ToLower(strings.TrimSpace(name))] = true
		}
		for _, name := range gateway.Names {
			if !allowed[strings.ToLower(strings.TrimSpace(name))] {
				return fmt.Errorf("platform.gateway.names contains %q, which is not in platform.internal.names; the API only signs the listed listener names", name)
			}
		}
	}
	return nil
}

// workloadTransport dials the internal API with this Gateway's workload client
// certificate and verifies the API against the current trust bundle. Both the
// certificate and the anchors are re-read per connection, so a staged CA
// rotation or a certificate renewal needs no restart.
type workloadTransport struct {
	enroller   *workloadidentity.Enroller
	trust      controlapi.TrustStore
	serverName string
}

func (t *workloadTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: t.tlsConfig()}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return client.Do(request)
}

func (t *workloadTransport) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// Verification is performed in VerifyConnection against the current
		// trust bundle, so rotation is observed without a restart.
		InsecureSkipVerify: true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			certificate, err := t.enroller.ClientCertificate(context.Background())
			if err != nil {
				return nil, err
			}
			return &certificate, nil
		},
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("internal API presented no certificate")
			}
			bundle, err := t.trust.TrustBundle(context.Background())
			if err != nil {
				return err
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(bundle) {
				return errors.New("internal trust bundle contains no certificate")
			}
			intermediates := x509.NewCertPool()
			for _, certificate := range state.PeerCertificates[1:] {
				intermediates.AddCert(certificate)
			}
			_, err = state.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots:         roots,
				Intermediates: intermediates,
				DNSName:       t.serverName,
				KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
			return err
		},
	}
}

func rootsFromTrust(trust controlapi.TrustStore) func(context.Context) (*x509.CertPool, error) {
	return func(ctx context.Context) (*x509.CertPool, error) {
		bundle, err := trust.TrustBundle(ctx)
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(bundle) {
			return nil, errors.New("internal trust bundle contains no certificate")
		}
		return roots, nil
	}
}
