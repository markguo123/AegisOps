package cli

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/agentruntime"
	"github.com/k8s-ai/k8s-ai/internal/controlapi"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"github.com/spf13/cobra"
)

func newAgentRuntimeCmd(deps Dependencies) *cobra.Command {
	var apiOrigin, caFile, stateDir, instance, workloadID, domain string
	cmd := &cobra.Command{
		Use:   "agent-runtime",
		Short: "Run the V5 Agent Runtime for personal conversations",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !workloadidentity.Identifier(instance) || !workloadidentity.Identifier(domain) ||
				!workloadidentity.Identifier(workloadID) || stateDir == "" {
				return errors.New("agent-runtime requires workload ID, instance, trust domain and state directory")
			}
			roots, _, err := executorTrust(caFile)
			if err != nil {
				return err
			}
			enroller := &workloadidentity.Enroller{
				BaseURL: apiOrigin, WorkloadID: workloadID, Dir: stateDir, Roots: roots,
				BootstrapToken: os.Getenv("AEGISOPS_RUNTIME_API_BOOTSTRAP_TOKEN"),
			}
			cert := workloadCertificate(enroller, domain, "api", "runtime", instance)
			transport := newWorkloadClientTransport(caFile, cert)
			defer transport.CloseIdleConnections()
			httpClient := &http.Client{Transport: transport, Timeout: 30 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			}
			api, err := controlclient.New(apiOrigin, httpClient)
			if err != nil {
				return err
			}
			cfg, err := deps.LoadConfig(loadOptionsFromFlags(cmd, false))
			if err != nil {
				return err
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			if _, err := cert(ctx); err != nil {
				return err
			}
			go enroller.Maintain(ctx, func(context.Context) (*x509.CertPool, error) {
				pool, _, err := executorTrust(caFile)
				return pool, err
			})
			engine := &agentruntime.GeneralEngine{
				Config: cfg, API: api, Checkpoints: controlapi.RuntimeClient{Origin: apiOrigin, HTTP: httpClient},
			}
			runner, err := agentruntime.New(api, instance, engine, agentruntime.RunnerOptions{Concurrency: cfg.Agent.RuntimeConcurrency})
			if err != nil {
				return err
			}
			return runner.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&apiOrigin, "api", "", "Platform API HTTPS origin")
	cmd.Flags().StringVar(&caFile, "ca", "", "Workload trust bundle file")
	cmd.Flags().StringVar(&stateDir, "state-dir", "", "Private workload certificate state directory")
	cmd.Flags().StringVar(&instance, "instance", "", "Runtime instance in the workload principal")
	cmd.Flags().StringVar(&workloadID, "api-workload-id", "", "Workload enrollment ID for API audience")
	cmd.Flags().StringVar(&domain, "trust-domain", "", "Workload trust domain")
	return cmd
}
