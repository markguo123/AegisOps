package controlapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/client-go/rest"
	"net/http"
	"testing"
	"time"
)

// Exercises real Worker -> mTLS Gateway -> mTLS API trusted fact delivery.
// Only Gateway has the simulated target kubeconfig.
func completeRuntimePodObservation(t *testing.T, f *fixture, upstream *execE2EUpstream, proposal store.RunExecutionProposal) string {
	t.Helper()
	ctx := t.Context()
	performOK := func(path, key, body string) []byte {
		t.Helper()
		res := perform(f.h, f.request(body, key, path))
		if res.Code != 200 {
			t.Fatalf("%s: %d %s", path, res.Code, res.Body)
		}
		return res.Body.Bytes()
	}
	// Complete TLS enrollment and server assembly before acquiring a short
	// execution lease. The real executor has these services ready beforehand.
	env := &execE2E{f: f}
	configureExecGateway(t, env, upstream, nil)
	performOK("/internal/v1/executions/claims", "observation-claim", `{"workerId":"worker","executorType":"cluster_tool","capabilities":[{"toolName":"pod_exec_observe","toolVersion":"1"}],"waitSeconds":0}`)
	path := "/internal/v1/executions/" + proposal.ExecutionID
	var issued struct {
		Data struct {
			LeaseID  string `json:"targetLeaseRef"`
			PermitID string `json:"permitId"`
		}
	}
	if err := json.Unmarshal(performOK(path+"/start-permits", "observation-permit", fmt.Sprintf(`{"claimGeneration":1,"specDigest":%q}`, proposal.SpecDigest)), &issued); err != nil {
		t.Fatal(err)
	}
	performOK("/internal/v1/start-permits/"+issued.Data.PermitID+"/consume", "observation-consume", fmt.Sprintf(`{"executionId":%q,"claimGeneration":1,"specDigest":%q,"dispatchId":"observe-dispatch"}`, proposal.ExecutionID, proposal.SpecDigest))
	performOK(path+"/started", "observation-start", fmt.Sprintf(`{"claimGeneration":1,"permitId":%q,"dispatchId":"observe-dispatch"}`, issued.Data.PermitID))
	claim, err := f.h.control.Store.GetCanonicalExecution(ctx, proposal.ExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	env.claim = *claim
	env.permit = store.ExecutionPermit{ExecutionID: proposal.ExecutionID, SpecDigest: proposal.SpecDigest, ClaimGeneration: 1, PermitID: issued.Data.PermitID, TargetLeaseRef: issued.Data.LeaseID, DispatchID: "observe-dispatch", ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true}}
	outcome, err := env.dispatch(ctx)
	if err != nil || !outcome.Confirmed || outcome.ObservationID == "" || upstream.execs.Load() != 0 {
		t.Fatalf("observation dispatched exec or failed: %+v %v", outcome, err)
	}
	fact, err := f.store.(store.GatewayObservationStore).GetGatewayObservation(ctx, outcome.ObservationID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(fact)
	if result := perform(f.h, f.request(string(raw), "forged-worker-fact", "/internal/v1/gateway/requests")); result.Code != 403 {
		t.Fatalf("Worker was permitted to attest its own observation: %d %s", result.Code, result.Body)
	}
	config, err := env.dispatcher.Gateway(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/namespaces/prod/pods/api", "/api/v1/namespaces/prod/pods", "/api/v1/namespaces/prod/pods/api/exec"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, config.Host+"/gateway/v1/clusters/cluster"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-AegisOps-Lease-ID", issued.Data.LeaseID)
		req.Header.Set("X-AegisOps-Execution-ID", proposal.ExecutionID)
		req.Header.Set("X-AegisOps-Spec-Digest", proposal.SpecDigest)
		req.Header.Set("X-AegisOps-Claim-Generation", "1")
		req.Header.Set("X-AegisOps-Permit-ID", issued.Data.PermitID)
		req.Header.Set("X-AegisOps-Dispatch-ID", "observe-dispatch")
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode == 200 || response.StatusCode == 101 {
			t.Fatalf("observation lease granted ordinary forwarding: %s", path)
		}
	}
	summary, _ := json.Marshal(map[string]any{"confirmed": true, "observationId": outcome.ObservationID})
	_, err = f.store.(interface {
		SubmitExecutionResult(context.Context, store.ExecutionFence, store.ExecutionResult) (*store.ExecutionResult, error)
	}).SubmitExecutionResult(ctx, claim.Fence, store.ExecutionResult{ResultID: "observation-result", Status: "succeeded", Summary: string(summary), EvidenceRefs: "[]"})
	if err != nil {
		t.Fatal(err)
	}
	return outcome.ObservationID
}
