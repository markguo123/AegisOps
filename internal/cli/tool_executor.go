package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"
)

func newToolExecutorCmd() *cobra.Command {
	var apiOrigin, gatewayOrigin, caFile, stateDir, instance, apiID, gatewayID, domain, kubectlBin string
	var maxBytes int
	cmd := &cobra.Command{
		Use:   "tool-executor",
		Short: "Run the V5 Tool Executor for bound cluster operations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if !workloadidentity.Identifier(instance) || !workloadidentity.Identifier(domain) ||
				!workloadidentity.Identifier(apiID) || !workloadidentity.Identifier(gatewayID) || apiID == gatewayID || stateDir == "" {
				return errors.New("tool-executor requires distinct workload IDs, instance, trust domain and state directory")
			}
			if maxBytes < 0 {
				return errors.New("max-output-bytes must not be negative")
			}
			for _, origin := range []string{apiOrigin, gatewayOrigin} {
				u, err := url.Parse(origin)
				if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" && u.Path != "/" ||
					u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
					return errors.New("tool-executor endpoints must be HTTPS origins")
				}
			}
			roots, _, err := executorTrust(caFile)
			if err != nil {
				return err
			}
			apiIdentity := &workloadidentity.Enroller{BaseURL: strings.TrimRight(apiOrigin, "/"), WorkloadID: apiID,
				BootstrapToken: os.Getenv("AEGISOPS_EXECUTOR_API_BOOTSTRAP_TOKEN"), Dir: filepath.Join(stateDir, "api"), Roots: roots}
			gatewayIdentity := &workloadidentity.Enroller{BaseURL: apiIdentity.BaseURL, WorkloadID: gatewayID,
				BootstrapToken: os.Getenv("AEGISOPS_EXECUTOR_GATEWAY_BOOTSTRAP_TOKEN"), Dir: filepath.Join(stateDir, "gateway"), Roots: roots}
			apiCert := workloadCertificate(apiIdentity, domain, "api", "tool-executor", instance)
			gatewayCert := workloadCertificate(gatewayIdentity, domain, "gateway", "tool-executor", instance)
			if _, err := apiCert(ctx); err != nil {
				return fmt.Errorf("enroll API identity: %w", err)
			}
			if _, err := gatewayCert(ctx); err != nil {
				return fmt.Errorf("enroll Gateway identity: %w", err)
			}
			refresh := func(context.Context) (*x509.CertPool, error) { pool, _, err := executorTrust(caFile); return pool, err }
			identityCtx, stopIdentity := context.WithCancel(ctx)
			defer stopIdentity()
			go apiIdentity.Maintain(identityCtx, refresh)
			go gatewayIdentity.Maintain(identityCtx, refresh)
			httpTransport := newWorkloadClientTransport(caFile, apiCert)
			defer httpTransport.CloseIdleConnections()
			httpClient := &http.Client{Transport: httpTransport, Timeout: 30 * time.Second}
			api, err := controlclient.New(apiOrigin, httpClient)
			if err != nil {
				return err
			}
			dispatcher := executionworker.ClusterDispatcher{KubectlBin: kubectlBin, MaxBytes: maxBytes, Gateway: func(ctx context.Context) (*rest.Config, error) {
				_, bundle, err := executorTrust(caFile)
				if err != nil {
					return nil, err
				}
				cert, err := gatewayCert(ctx)
				if err != nil {
					return nil, err
				}
				key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
				if err != nil {
					return nil, err
				}
				var chain []byte
				for _, der := range cert.Certificate {
					chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
				}
				return &rest.Config{Host: gatewayOrigin, TLSClientConfig: rest.TLSClientConfig{
					CAData: bundle, CertData: chain, KeyData: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
				}}, nil
			}}
			worker, err := executionworker.NewRemote(api, []controlclient.Capability{
				{ToolName: executionworker.KubectlToolName, ToolVersion: "1"},
				{ToolName: executionworker.KubectlToolName, ToolVersion: "2"},
				{ToolName: executionworker.KubectlToolName, ToolVersion: executionworker.KubectlReadVersion},
				{ToolName: executionworker.PodExecObserveTool, ToolVersion: "1"},
				{ToolName: "get_deployment", ToolVersion: "1"},
				{ToolName: "get_pod", ToolVersion: "1"},
				{ToolName: "get_pods", ToolVersion: "1"},
				{ToolName: "get_events", ToolVersion: "1"},
				{ToolName: "get_resource", ToolVersion: "1"},
				{ToolName: "scan_cluster", ToolVersion: "1"},
				{ToolName: "diagnose_resource", ToolVersion: "1"},
				{ToolName: "node_metrics", ToolVersion: "1"},
				{ToolName: "operation_prepare", ToolVersion: "1"},
				{ToolName: "get_secret_info", ToolVersion: "1"},
				{ToolName: "get_secret_value", ToolVersion: "1"},
				{ToolName: "create_validate", ToolVersion: "1"},
				{ToolName: "create_resource", ToolVersion: "1"},
				{ToolName: "kubectl", ToolVersion: "4"},
				{ToolName: "list_resources", ToolVersion: "1"},
				{ToolName: "get_logs", ToolVersion: "1"},
				{ToolName: executionworker.PodLogObserveTool, ToolVersion: "1"},
				{ToolName: "scale_deployment", ToolVersion: "1"},
			},
				dispatcher, executionworker.Config{ExecutorType: "cluster_tool", WorkerID: instance, UploadOutput: executionworker.HTTPOutputUploader(httpClient, apiOrigin)})
			if err != nil {
				return err
			}
			return worker.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&apiOrigin, "api", "", "Platform API HTTPS origin")
	cmd.Flags().StringVar(&gatewayOrigin, "gateway", "", "Access Gateway HTTPS origin")
	cmd.Flags().StringVar(&caFile, "ca", "", "Workload trust bundle file")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "Private workload certificate state directory")
	cmd.Flags().StringVar(&instance, "instance", "", "Worker instance in both workload principals")
	cmd.Flags().StringVar(&apiID, "api-workload-id", "", "Workload enrollment ID for API audience")
	cmd.Flags().StringVar(&gatewayID, "gateway-workload-id", "", "Workload enrollment ID for Gateway audience")
	cmd.Flags().StringVar(&domain, "trust-domain", "", "Workload trust domain")
	cmd.Flags().StringVar(&kubectlBin, "kubectl", "", "kubectl binary path (default: PATH lookup)")
	cmd.Flags().IntVar(&maxBytes, "max-output-bytes", 0, "per-command output limit in bytes (default 64KB)")
	return cmd
}

func executorTrust(path string) (*x509.CertPool, []byte, error) {
	bundle, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read workload trust bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(bundle) {
		return nil, nil, errors.New("invalid workload trust bundle")
	}
	return pool, bundle, nil
}

func workloadCertificate(enroller *workloadidentity.Enroller, domain, audience, role, instance string) func(context.Context) (tls.Certificate, error) {
	principal := "spiffe://" + domain + "/" + audience + "/" + role + "/" + instance
	return func(ctx context.Context) (tls.Certificate, error) {
		cert, err := enroller.ClientCertificate(ctx)
		if err != nil {
			return tls.Certificate{}, err
		}
		if len(cert.Certificate) == 0 {
			return tls.Certificate{}, errors.New("empty workload certificate")
		}
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil || len(leaf.URIs) != 1 || leaf.URIs[0].String() != principal {
			return tls.Certificate{}, errors.New("workload certificate does not match service identity")
		}
		return cert, nil
	}
}

func newWorkloadClientTransport(caFile string, certificate func(context.Context) (tls.Certificate, error)) *http.Transport {
	return &http.Transport{DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		pool, _, err := executorTrust(caFile)
		if err != nil {
			return nil, err
		}
		cert, err := certificate(ctx)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{
			MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: pool, Certificates: []tls.Certificate{cert},
		}}
		return dialer.DialContext(ctx, network, addr)
	}}
}
