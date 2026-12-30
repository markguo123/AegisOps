package controlapi

import (
	"context"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

type readFactStore struct {
	executioncontrol.Store
	fact *model.PodExecObservation
}

func (s readFactStore) GetGatewayObservation(context.Context, string) (*model.PodExecObservation, error) {
	if s.fact == nil {
		return nil, store.ErrNotFound
	}
	return s.fact, nil
}
func (s readFactStore) RecordGatewayObservation(context.Context, store.ExecutionFence, string, model.PodExecObservation) error {
	return nil
}

func TestResourceReadRequiresGatewayFactNotWorkerSummary(t *testing.T) {
	claim := &store.CanonicalExecutionClaim{ExecutionSpec: store.ExecutionSpec{ExecutionID: "execution", SpecDigest: "digest", CredentialVersion: "version"}, Fence: store.ExecutionFence{Generation: 2}}
	valid := model.PodExecObservation{Kind: "resource_read_observation", ExecutionID: "execution", Generation: 2, SpecDigest: "digest", CredentialVersion: "version", NextPageTokenDigest: store.ExecutionFieldDigest("gateway-confirmed")}
	for _, mode := range []string{"missing", "exec-kind", "different-execution", "old-generation", "changed-spec", "rotated-credential", "valid"} {
		t.Run(mode, func(t *testing.T) {
			copy := valid
			var fact *model.PodExecObservation = &copy
			switch mode {
			case "missing":
				fact = nil
			case "exec-kind":
				copy.Kind = "pod_exec_observation"
			case "different-execution":
				copy.ExecutionID = "other"
			case "old-generation":
				copy.Generation = 1
			case "changed-spec":
				copy.SpecDigest = "changed"
			case "rotated-credential":
				copy.CredentialVersion = "rotated"
			}
			h := &Handler{control: &executioncontrol.Service{Store: readFactStore{fact: fact}}}
			result, err := h.resourceReadFact(t.Context(), claim)
			if mode == "valid" {
				if err != nil || result.NextPageTokenDigest != store.ExecutionFieldDigest("gateway-confirmed") {
					t.Fatal(result, err)
				}
			} else if err == nil {
				t.Fatal("untrusted Worker cursor could acquire authority", mode)
			}
		})
	}
}
