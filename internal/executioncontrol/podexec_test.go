package executioncontrol

import (
	"context"
	"encoding/json"
	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"strings"
	"testing"
	"time"
)

type observationFixture struct {
	Store
	fact  model.PodExecObservation
	claim store.CanonicalExecutionClaim
	state store.ExecutionStartState
}

func (f *observationFixture) GetGatewayObservation(context.Context, string) (*model.PodExecObservation, error) {
	return &f.fact, nil
}
func (f *observationFixture) RecordGatewayObservation(context.Context, store.ExecutionFence, string, model.PodExecObservation) error {
	panic("not a write fixture")
}
func (f *observationFixture) GetCanonicalExecution(context.Context, string) (*store.CanonicalExecutionClaim, error) {
	return &f.claim, nil
}
func (f *observationFixture) GetExecutionStartState(context.Context, string) (*store.ExecutionStartState, error) {
	return &f.state, nil
}

type versionOnly string

func (v versionOnly) ExecutionVersion(context.Context, string) (string, error) { return string(v), nil }

func TestPreparePodExecRequiresBoundGatewayFact(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*observationFixture, *store.ExecutionSpec, *cmdplan.PodExecRequest)
	}{
		{"valid", nil},
		{"wrong actor", func(_ *observationFixture, s *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { s.ActorID = "other" }},
		{"cross run", func(_ *observationFixture, s *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { s.RunID = "other" }},
		{"cross session", func(_ *observationFixture, s *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { s.SessionID = "other" }},
		{"wrong cluster", func(_ *observationFixture, s *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { s.Target = "other" }},
		{"wrong logical call", func(_ *observationFixture, s *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { s.ToolCallID = "other" }},
		{"wrong argv", func(_ *observationFixture, _ *store.ExecutionSpec, r *cmdplan.PodExecRequest) {
			r.Argv = []string{"uname"}
		}},
		{"wrong container", func(_ *observationFixture, _ *store.ExecutionSpec, r *cmdplan.PodExecRequest) { r.Container = "other" }},
		{"wrong namespace", func(_ *observationFixture, _ *store.ExecutionSpec, r *cmdplan.PodExecRequest) { r.Namespace = "other" }},
		{"wrong pod", func(_ *observationFixture, _ *store.ExecutionSpec, r *cmdplan.PodExecRequest) { r.Pod = "other" }},
		{"expired", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.ExpiresAt = time.Now().Add(-time.Second)
		}},
		{"RBAC rejected", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.RBACAllowed = false
		}},
		{"failed fact", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.Failure = "observation_denied"
		}},
		{"no instance", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.ContainerID = ""
		}},
		{"no isolation", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.IsolationSnapshot = ""
		}},
		{"stale credential", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.CredentialVersion = "old"
		}},
		{"stale generation", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) { f.fact.Generation++ }},
		{"wrong spec digest", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.fact.SpecDigest = "other"
		}},
		{"Worker unfinished", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.state.Status = "running"
		}},
		{"legacy observation", func(f *observationFixture, _ *store.ExecutionSpec, _ *cmdplan.PodExecRequest) {
			f.claim.ToolName = "get_pod"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := cmdplan.PodExecRequest{Namespace: "prod", Pod: "api", Argv: []string{"ps", "-ef"}}
			s := store.ExecutionSpec{ExecutionID: "exec", RunID: "run", SessionID: "session", ActorID: "actor", ToolCallID: "call", Target: "cluster", ApprovalID: "approval", CredentialVersion: "version"}
			target, _ := json.Marshal(model.PodExecObserveTarget{ClusterID: "cluster", Namespace: "prod", Name: "api", ArgvDigest: cmdplan.ArgvDigest(r.Argv), Verb: "create", ToolCallID: "call"})
			f := &observationFixture{fact: model.PodExecObservation{ObservationID: "fact", ExecutionID: "observe", Generation: 1, SpecDigest: "digest", CredentialVersion: "version", PodUID: "uid", Container: "app", ContainerID: "containerd://1", IsolationSnapshot: "snapshot", Verb: "create", RBACAllowed: true, ExpiresAt: time.Now().Add(time.Minute)}, claim: store.CanonicalExecutionClaim{ExecutionSpec: store.ExecutionSpec{ExecutionID: "observe", RunID: "run", SessionID: "session", ActorID: "actor", ToolCallID: "call.observe", ToolName: "pod_exec_observe", ToolVersion: "1", ExecutorType: "cluster_tool", Arguments: "{}", Target: string(target), ApprovalKind: "auto_read", CredentialVersion: "version", SpecDigest: "digest"}, Fence: store.ExecutionFence{Generation: 1}}, state: store.ExecutionStartState{Status: "succeeded"}}
			if tc.mutate != nil {
				tc.mutate(f, &s, &r)
			}
			service := Service{Store: f, Versions: versionOnly("version")}
			frozen, preview, err := service.PrepareRunPodExec(t.Context(), s, r, "fact")
			if tc.mutate != nil {
				if err == nil || frozen != nil || preview != "" {
					t.Fatal("accepted mismatched observation")
				}
				return
			}
			if err != nil || frozen.ToolVersion != "2" || frozen.ApprovalKind != "human" || !strings.Contains(frozen.Target, `"observationId":"fact"`) || preview != "kubectl exec -n prod api -c app -- ps -ef" {
				t.Fatalf("invalid frozen execution: %+v %q %v", frozen, preview, err)
			}
		})
	}
}

func TestPodExecCommandStorageAndDenyPolicy(t *testing.T) {
	s := Service{PodExecDenyOps: []string{"forbidden"}}
	for _, argv := range [][]string{{"forbidden"}, {"echo", "password=private-value"}, {"echo", strings.Repeat("x", 9000)}} {
		if s.ValidPodExecCommand(cmdplan.PodExecRequest{Namespace: "prod", Pod: "api", Argv: argv}) {
			t.Fatalf("unsafe persistent command accepted: %s", argv[0])
		}
	}
}
