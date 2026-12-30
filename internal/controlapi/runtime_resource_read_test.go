package controlapi

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/store"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
)

// Simulates a compromised Worker receipt without altering the Gateway journal.
type forgedCursorRuntimeStore struct{ executioncontrol.RuntimeStore }

func (s forgedCursorRuntimeStore) ReadRunExecution(ctx context.Context, fence store.RunFence, id string) (*store.ExecutionView, error) {
	view, err := s.RuntimeStore.ReadRunExecution(ctx, fence, id)
	if err != nil || view.Result == nil {
		return view, err
	}
	var summary map[string]any
	if json.Unmarshal(view.Result.Summary, &summary) != nil {
		return view, err
	}
	summary["nextPageCursor"] = "worker-invented-cursor"
	view.Result.Summary, _ = json.Marshal(summary)
	return view, nil
}

func serveStructuredReadFixture(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer target-credential" {
		return false
	}
	if strings.HasSuffix(r.URL.Path, "/log") {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "application started\nAuthorization: Bearer fixture-sensitive-token\n")
		return true
	}
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 4 {
		return false
	}
	last := parts[len(parts)-1]
	resource := last
	name := ""
	mapping := map[string]string{"pods": "Pod", "deployments": "Deployment", "statefulsets": "StatefulSet", "daemonsets": "DaemonSet", "nodes": "Node", "services": "Service", "endpointslices": "EndpointSlice", "persistentvolumeclaims": "PersistentVolumeClaim", "persistentvolumes": "PersistentVolume", "configmaps": "ConfigMap"}
	if _, ok := mapping[resource]; !ok {
		resource = parts[len(parts)-2]
		name = last
	}
	kind, ok := mapping[resource]
	if !ok {
		return false
	}
	// Preserve the older baseline fixture and its call counters.
	if kind == "Deployment" && name == "api" {
		return false
	}
	ns := ""
	for i, p := range parts {
		if p == "namespaces" && i+1 < len(parts) {
			ns = parts[i+1]
		}
	}
	object := func(name string) map[string]any {
		api := "v1"
		if strings.Contains(r.URL.Path, "/apis/apps/") {
			api = "apps/v1"
		}
		if kind == "EndpointSlice" {
			api = "discovery.k8s.io/v1"
		}
		obj := map[string]any{"apiVersion": api, "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + kind, "resourceVersion": "17"}}
		switch kind {
		case "Pod":
			obj["spec"] = map[string]any{"containers": []any{map[string]any{"name": "app", "image": "stable"}}}
			obj["status"] = map[string]any{"phase": "Running"}
		case "Deployment", "StatefulSet", "DaemonSet":
			obj["spec"] = map[string]any{"replicas": 1, "selector": map[string]any{"matchLabels": map[string]string{"app": "sample"}}}
			obj["status"] = map[string]any{"readyReplicas": 1, "observedGeneration": 1}
		case "ConfigMap":
			obj["data"] = map[string]string{"password": "fixture-config-password", "safe": "value"}
		case "PersistentVolumeClaim":
			obj["spec"] = map[string]any{"volumeName": "sample"}
		case "PersistentVolume":
			obj["spec"] = map[string]any{"claimRef": map[string]any{"namespace": "prod", "name": "sample", "uid": "uid-PersistentVolumeClaim"}}
		case "EndpointSlice":
			obj["addressType"] = "IPv4"
			obj["endpoints"] = []any{map[string]any{"addresses": []string{"10.0.0.2"}, "conditions": map[string]bool{"ready": true}}}
		}
		return obj
	}
	w.Header().Set("Content-Type", "application/json")
	if name != "" {
		if name == "missing" {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","reason":"NotFound","code":404,"message":"not found"}`)
			return true
		}
		_ = json.NewEncoder(w).Encode(object(name))
		return true
	}
	next := "next-page"
	item := "sample"
	if r.URL.Query().Get("continue") != "" {
		if r.URL.Query().Get("continue") != "next-page" {
			w.WriteHeader(403)
			return true
		}
		next = ""
		item = "second"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": object(item)["apiVersion"], "kind": kind + "List", "metadata": map[string]string{"continue": next}, "items": []any{object(item)}})
	return true
}

func testStructuredReadChain(t *testing.T, api *controlclient.Client, send, sendReplica func(string, string) *httptest.ResponseRecorder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	wait := func(p controlclient.RunExecutionProposal) controlclient.RunExecutionView {
		t.Helper()
		for {
			view, err := api.ReadRunExecution(ctx, rand.Text(), "run", 1, p)
			if err != nil {
				t.Fatal(err)
			}
			if view.Result != nil {
				return view
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	propose := func(name string, q ktools.RemoteReadQuery) controlclient.RunExecutionProposal {
		t.Helper()
		p, err := api.ProposeResourceRead(ctx, rand.Text(), "run", 1, rand.Text(), name, q)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, kind := range ktools.RemoteReadKinds(false, func(string) bool { return false }) {
		t.Run("get-"+kind, func(t *testing.T) {
			ns := "prod"
			if kind == "Node" || kind == "PersistentVolume" {
				ns = ""
			}
			q := ktools.RemoteReadQuery{Kind: kind, Namespace: ns, Name: "sample"}
			p := propose("get_resource", q)
			v := wait(p)
			if v.Status != "succeeded" || strings.Contains(string(v.Result.Summary), "fixture-config-password") {
				t.Fatalf("unsafe or failed read %s: %s", v.Status, v.Result.Summary)
			}
			q.Name = "missing"
			v = wait(propose("get_resource", q))
			if v.Status != "failed" {
				t.Fatalf("missing object incorrectly succeeded: %s", v.Result.Summary)
			}
		})
	}
	for _, kind := range ktools.RemoteReadKinds(true, func(string) bool { return false }) {
		t.Run("list-"+kind, func(t *testing.T) {
			ns := "prod"
			if kind == "Node" || kind == "PersistentVolume" {
				ns = ""
			}
			q := ktools.RemoteReadQuery{Kind: kind, Namespace: ns, Limit: 2, LabelSelector: "app=sample"}
			p := propose("list_resources", q)
			v := wait(p)
			if v.Status != "succeeded" {
				t.Fatalf("list failed: %s", v.Result.Summary)
			}
			q.Continue = p.ExecutionID
			request, _ := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": rand.Text(), "executionSpec": map[string]any{"toolName": "list_resources", "toolVersion": "1", "arguments": map[string]any{"readQuery": q}}})
			if kind == "Pod" {
				forged := sendReplica("forged-cursor-"+rand.Text(), string(request))
				if forged.Code != 403 {
					t.Fatalf("Worker-invented cursor accepted: %d %s", forged.Code, forged.Body)
				}
			}
			resumed := sendReplica(rand.Text(), string(request))
			var receipt struct {
				Data controlclient.RunExecutionProposal
			}
			if resumed.Code != 200 || json.Unmarshal(resumed.Body.Bytes(), &receipt) != nil {
				t.Fatalf("cross-replica continuation failed: %d %s", resumed.Code, resumed.Body)
			}
			p = receipt.Data
			v = wait(p)
			if v.Status != "succeeded" || !strings.Contains(string(v.Result.Summary), "second") {
				t.Fatalf("continuation failed: %s", v.Result.Summary)
			}
			q.Namespace = "other"
			raw, _ := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": rand.Text(), "executionSpec": map[string]any{"toolName": "list_resources", "toolVersion": "1", "arguments": map[string]any{"readQuery": q}}})
			res := send(rand.Text(), string(raw))
			if res.Code != 403 && res.Code != 400 {
				t.Fatalf("cross-scope cursor accepted: %d %s", res.Code, res.Body)
			}
		})
	}
	for _, instance := range []string{"current", "previous"} {
		q := ktools.RemoteReadQuery{Namespace: "prod", Name: "sample", Container: "app", Instance: instance, TailLines: 25, SinceSeconds: 60}
		observed := propose("get_logs", q)
		v := wait(observed)
		if v.Status != "succeeded" {
			t.Fatalf("log observation failed: %s", v.Result.Summary)
		}
		q.ObservationID = observed.ExecutionID
		v = wait(propose("get_logs", q))
		if v.Status != "succeeded" || !strings.Contains(string(v.Result.Summary), "application started") || strings.Contains(string(v.Result.Summary), "fixture-sensitive-token") {
			t.Fatalf("logs failed or leaked: %s", v.Result.Summary)
		}
	}
	for _, kind := range []string{"Secret", "Event", "Namespace", "Endpoints", "StorageClass", "ReplicaSet"} {
		raw, _ := json.Marshal(map[string]any{"claimGeneration": 1, "toolCallId": rand.Text(), "executionSpec": map[string]any{"toolName": "list_resources", "toolVersion": "1", "arguments": map[string]any{"readQuery": ktools.RemoteReadQuery{Kind: kind, Namespace: "prod", Limit: 2}}}})
		res := send(rand.Text(), string(raw))
		if res.Code != 400 {
			t.Errorf("unexpected kind accepted: %s %d", kind, res.Code)
		}
	}
}
