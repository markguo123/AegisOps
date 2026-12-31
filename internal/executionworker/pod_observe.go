package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/client-go/rest"
)

const PodExecObserveTool = "pod_exec_observe"

func PodExecObserveSpec(spec store.ExecutionSpec) (model.PodExecObserveTarget, error) {
	var t model.PodExecObserveTarget
	if spec.ToolName != PodExecObserveTool || spec.ToolVersion != "1" || spec.ExecutorType != "cluster_tool" || spec.Arguments != "{}" || spec.ApprovalKind != "auto_read" || !decodeObject(spec.Target, &t) || !workloadidentity.Identifier(t.ClusterID) || !workloadidentity.Identifier(t.Namespace) || !workloadidentity.Identifier(t.Name) || t.Container != "" && !workloadidentity.Identifier(t.Container) || !workloadidentity.Identifier(t.ArgvDigest) || t.Verb != "create" || t.ToolCallID == "" || spec.ToolCallID != t.ToolCallID+".observe" {
		return t, errUnsupportedClusterSpec
	}
	return t, nil
}

func FreezeObservedPodExec(spec store.ExecutionSpec, req cmdplan.PodExecRequest, fact model.PodExecObservation) (*store.ExecutionSpec, string, error) {
	req.Container = fact.Container
	preview := cmdplan.KubectlExecCommand(req)
	spec.ToolName, spec.ToolVersion = KubectlToolName, "2"
	t := podExecTarget{ClusterID: spec.Target, Namespace: req.Namespace, Kind: "Pod", Resource: "pods", Name: req.Pod, UID: fact.PodUID, PodUID: fact.PodUID, Container: fact.Container, ContainerID: fact.ContainerID, ArgvDigest: cmdplan.ArgvDigest(req.Argv), ObservationID: fact.ObservationID, IsolationSnapshot: fact.IsolationSnapshot, ExecVerb: fact.Verb}
	frozen, err := freezeChatSpec(spec, t, struct{ Command string }{preview}, func(s store.ExecutionSpec) error { _, err := podExecSpec(s); return err })
	return frozen, preview, err
}

func (r ClusterLeaseResolver) resolvePodObserve(ctx context.Context, claim store.CanonicalExecutionClaim) (string, error) {
	t, err := PodExecObserveSpec(claim.ExecutionSpec)
	if err != nil {
		return "", err
	}
	version, err := r.Credentials.ExecutionVersion(ctx, t.ClusterID)
	if err != nil || version != claim.CredentialVersion {
		return "", ErrCredentialVersionChanged
	}
	if err := authorizePodObserve(ctx, r.Authorizer, claim.ActorID, t); err != nil {
		return "", err
	}
	c := ClusterLeaseConstraints{ActorID: claim.ActorID, WorkerID: claim.Fence.WorkerID, ClaimGeneration: claim.Fence.Generation, SpecDigest: claim.SpecDigest, CredentialVersion: version, Resource: "pods", Namespace: t.Namespace, Name: t.Name, Verbs: []string{"get"}, ObserveExec: true, Container: t.Container, ArgvDigest: t.ArgvDigest, ExecVerb: t.Verb}
	return r.createLease(ctx, claim, t.ClusterID, c)
}

func authorizePodObserve(ctx context.Context, auth ClusterAuthorizer, actor string, t model.PodExecObserveTarget) error {
	if err := auth.Authorize(ctx, actor, authz.Target{ClusterID: t.ClusterID, Namespace: t.Namespace, Resource: "/pods", Name: t.Name, Actions: []string{authz.ActionRead}}); err != nil {
		return err
	}
	return auth.Authorize(ctx, actor, authz.Target{ClusterID: t.ClusterID, Namespace: t.Namespace, Resource: "/pods", Subresource: "exec", Name: t.Name, Actions: []string{authz.ActionOperate}})
}

func (d ClusterDispatcher) dispatchPodObserve(ctx context.Context, request DispatchRequest) (Outcome, error) {
	t, err := PodExecObserveSpec(request.Claim.ExecutionSpec)
	if err != nil || d.Gateway == nil {
		return Outcome{}, errUnsupportedClusterSpec
	}
	config, err := d.Gateway(ctx)
	if err != nil || config == nil || config.TLSClientConfig.Insecure {
		return Outcome{}, errors.New("observation gateway unavailable")
	}
	u, err := url.Parse(config.Host)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return Outcome{}, errors.New("invalid observation gateway")
	}
	u.Path = "/gateway/v1/clusters/" + t.ClusterID + "/api/v1/namespaces/" + t.Namespace + "/pods/" + t.Name
	config = rest.CopyConfig(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return execDispatchTransport{next: next, permit: request.Permit}
	})
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return Outcome{}, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Outcome{}, err
	}
	r.Header.Set("X-AegisOps-Observe-Exec", "1")
	r.Header.Set("X-Request-ID", store.ExecutionFieldDigest(request.Permit.DispatchID))
	response, err := client.Do(r)
	if err != nil {
		return Outcome{}, err
	}
	defer response.Body.Close()
	var result struct {
		ObservationID string `json:"observationId"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1025))
	decoder.DisallowUnknownFields()
	if response.StatusCode != 200 {
		return Outcome{}, fmt.Errorf("Pod observation not confirmed (HTTP %d)", response.StatusCode)
	}
	if decoder.Decode(&result) != nil || decoder.Decode(new(any)) != io.EOF || !workloadidentity.Identifier(result.ObservationID) {
		return Outcome{}, errors.New("Pod observation not confirmed")
	}
	return Outcome{Confirmed: true, Goal: GoalMet, ObservationID: result.ObservationID}, nil
}
