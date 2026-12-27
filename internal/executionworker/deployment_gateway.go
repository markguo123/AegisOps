package executionworker

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
)

func (dispatcher ClusterDispatcher) resolveDeploymentGateway(ctx context.Context, request DispatchRequest, cluster string) (ClusterRunner, error) {
	if dispatcher.Gateway == nil || !workloadidentity.Identifier(cluster) {
		return nil, errors.New("Deployment access gateway unavailable")
	}
	config, err := dispatcher.Gateway(ctx)
	if err != nil || config == nil || config.TLSClientConfig.Insecure {
		return nil, errors.New("Deployment access gateway unavailable")
	}
	base, err := url.Parse(config.Host)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
		base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || base.RawPath != "" || base.Path != "" && base.Path != "/" {
		return nil, errors.New("invalid Deployment access gateway origin")
	}
	config = rest.CopyConfig(config)
	base.Path = "/gateway/v1/clusters/" + cluster
	config.Host = base.String()
	config.ContentType = "application/json"
	config.AcceptContentTypes = "application/json"
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return execDispatchTransport{next: next, permit: request.Permit}
	})
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return executor.NewGatewayDeploymentRunner(config, client)
}
