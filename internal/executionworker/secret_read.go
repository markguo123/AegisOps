package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"io"
	"k8s.io/client-go/rest"
	"net/http"
	"strings"
	"time"
)

func DecodeSecretRead(spec store.ExecutionSpec) (secretread.Target, error) {
	var t secretread.Target
	if !secretread.Name(spec.ToolName) || spec.ToolVersion != "1" || spec.ExecutorType != "cluster_tool" || spec.Arguments != "{}" || !decodeObject(spec.Target, &t) || t.ClusterID == "" || t.Info != (spec.ToolName == "get_secret_info") {
		return t, errUnsupportedClusterSpec
	}
	q, e := t.Query.Normalize(t.Info, "")
	a, _ := json.Marshal(q)
	b, _ := json.Marshal(t.Query)
	if e != nil || string(a) != string(b) || !t.Info && len(q.Keys) != 1 {
		return t, errUnsupportedClusterSpec
	}
	return t, nil
}
func (r ClusterLeaseResolver) resolveSecretRead(ctx context.Context, c store.CanonicalExecutionClaim) (string, error) {
	t, e := DecodeSecretRead(c.ExecutionSpec)
	if e != nil {
		return "", e
	}
	v, e := r.Credentials.ExecutionVersion(ctx, t.ClusterID)
	if e != nil || v != c.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if e = r.Authorizer.Authorize(ctx, c.ActorID, t.Access()); e != nil {
		return "", e
	}
	return r.createLease(ctx, c, t.ClusterID, ClusterLeaseConstraints{SecretRead: &t, ActorID: c.ActorID, WorkerID: c.Fence.WorkerID, ClaimGeneration: c.Fence.Generation, SpecDigest: c.SpecDigest, CredentialVersion: v})
}
func (d ClusterDispatcher) dispatchSecretRead(ctx context.Context, r DispatchRequest) (Outcome, error) {
	t, e := DecodeSecretRead(r.Claim.ExecutionSpec)
	if e != nil {
		return Outcome{}, e
	}
	config, e := d.clusterReadGatewayConfig(ctx, t.ClusterID)
	if e != nil {
		return Outcome{}, e
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper { return secretTransport{next: next, permit: r.Permit} })
	client, e := rest.HTTPClientFor(config)
	if e != nil {
		return Outcome{}, e
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for {
		req, e := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(config.Host, "/")+t.URI(), nil)
		if e != nil {
			return Outcome{}, e
		}
		response, e := client.Do(req)
		if e != nil {
			return Outcome{}, e
		}
		raw, e := io.ReadAll(io.LimitReader(response.Body, 128<<10))
		response.Body.Close()
		if e != nil {
			return Outcome{}, e
		}
		if response.StatusCode == 425 {
			select {
			case <-ctx.Done():
				return Outcome{}, ctx.Err()
			case <-time.After(200 * time.Millisecond):
				continue
			}
		}
		if response.StatusCode != 200 {
			return Outcome{}, errors.New("Secret delivery denied or unavailable")
		}
		var result struct {
			ObservationID string              `json:"observationId"`
			Delivery      secretread.Delivery `json:"delivery"`
		}
		if json.Unmarshal(raw, &result) != nil || result.Delivery.Result == nil {
			return Outcome{}, errors.New("invalid Secret delivery")
		}
		code := 0
		if result.Delivery.Result.ErrorCode != "" {
			code = 1
		}
		return Outcome{Confirmed: true, ExitCode: &code, Goal: GoalMet, ResourceResult: result.Delivery.Result, ObservationID: result.ObservationID}, nil
	}
}

type secretTransport struct {
	next   http.RoundTripper
	permit store.ExecutionPermit
}

func (t secretTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := r.Clone(r.Context())
	c.Header = r.Header.Clone()
	c.Header.Set("X-AegisOps-Secret-Read", "1")
	return (execDispatchTransport{next: t.next, permit: t.permit}).RoundTrip(c)
}
