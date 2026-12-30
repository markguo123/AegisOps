package controlapi

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/k8s-ai/k8s-ai/internal/auth"
	"github.com/k8s-ai/k8s-ai/internal/cluster"
	"github.com/k8s-ai/k8s-ai/internal/controlclient"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type operationFixture struct {
	mu                            sync.Mutex
	objects                       map[string]map[string]any
	patches, creates, secretReads int
	dryRuns                       int
}

func newOperationFixture() *operationFixture {
	return &operationFixture{objects: map[string]map[string]any{}}
}
func (f *operationFixture) serve(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") != "Bearer target-credential" {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api":
		fmt.Fprint(w, `{"kind":"APIVersions","apiVersion":"v1","versions":["v1"],"serverAddressByClientCIDRs":[]}`)
		return true
	case "/apis":
		fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"apps","versions":[{"groupVersion":"apps/v1","version":"v1"}],"preferredVersion":{"groupVersion":"apps/v1","version":"v1"}}]}`)
		return true
	case "/api/v1":
		fmt.Fprint(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","list","create","patch"]},{"name":"secrets","singularName":"secret","namespaced":true,"kind":"Secret","verbs":["get","list","create"]}]}`)
		return true
	case "/apis/apps/v1":
		fmt.Fprint(w, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"apps/v1","resources":[{"name":"deployments","singularName":"deployment","namespaced":true,"kind":"Deployment","verbs":["get","list","patch","update"]}]}`)
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/prod/secrets") && r.Method == "GET" {
		obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]any{"name": "private", "namespace": "prod", "resourceVersion": "42"}, "data": map[string]string{"token": base64.StdEncoding.EncodeToString([]byte("fixture-current-only-private-value")), "other": base64.StdEncoding.EncodeToString([]byte("unrequested-private-value"))}}
		if strings.HasSuffix(r.URL.Path, "/secrets") {
			json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "SecretList", "items": []any{obj}})
		} else {
			f.secretReads++
			json.NewEncoder(w).Encode(obj)
		}
		return true
	}
	if r.URL.Path == "/apis/apps/v1/namespaces/prod/deployments/api" && r.Method == "PATCH" {
		if r.URL.Query().Get("dryRun") != "All" {
			f.patches++
		} else {
			f.dryRuns++
		}
		fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api","namespace":"prod","uid":"observed-uid","resourceVersion":"43"},"spec":{"replicas":1}}`)
		return true
	}
	if r.Method == "POST" && (r.URL.Path == "/api/v1/namespaces/prod/configmaps" || r.URL.Path == "/api/v1/namespaces/prod/secrets") {
		var obj map[string]any
		if json.NewDecoder(r.Body).Decode(&obj) != nil {
			w.WriteHeader(400)
			return true
		}
		meta := obj["metadata"].(map[string]any)
		path := r.URL.Path + "/" + meta["name"].(string)
		if _, ok := f.objects[path]; ok {
			w.WriteHeader(409)
			fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"AlreadyExists","code":409}`)
			return true
		}
		if r.URL.Query().Get("dryRun") == "All" {
			f.dryRuns++
		} else {
			f.creates++
			f.objects[path] = obj
		}
		meta["uid"] = "created-uid"
		meta["resourceVersion"] = "1"
		meta["generation"] = float64(1)
		json.NewEncoder(w).Encode(obj)
		return true
	}
	if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/prod/configmaps/created") {
		if obj, ok := f.objects[r.URL.Path]; ok {
			json.NewEncoder(w).Encode(obj)
		} else {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`)
		}
		return true
	}
	return false
}
func test04EChain(t *testing.T, db store.Store, f *fixture, api *controlclient.Client, kubectl string, cipher *cluster.Cipher, upstream *operationFixture, gateway *httptest.Server, runtimeHTTP *http.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	must := func(e error) {
		t.Helper()
		if e != nil {
			_, _, line, _ := runtime.Caller(1)
			t.Fatalf("step at line %d: %v", line, e)
		}
	}
	user, e := db.Users().GetByUsername(ctx, "admin")
	must(e)
	wait := func(p controlclient.RunExecutionProposal) controlclient.RunExecutionView {
		t.Helper()
		for {
			v, e := api.ReadRunExecution(ctx, rand.Text(), "run", 1, p)
			must(e)
			if v.Result != nil || v.Status == "canceled" {
				return v
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	approve := func(p controlclient.RunExecutionProposal) {
		t.Helper()
		a, e := db.(store.TaskApprovalStore).GetApproval(ctx, p.ApprovalID)
		must(e)
		must(db.(store.TaskApprovalStore).DecideApproval(ctx, p.ApprovalID, a.Revision, "approve", user.ID))
		f.h.Notify("cluster_tool")
	}
	// Real kubectl uses the same controlled argv bridge and Gateway-forced dry run.
	if kubectl != "" {
		p, e := api.ProposeOperation(ctx, rand.Text(), "run", 1, "native-prepare", "kubectl annotate deployment/api -n prod purpose=diagnostic", "")
		must(e)
		v := wait(p)
		if v.Status != "succeeded" {
			t.Fatalf("native preparation %s %s", v.Status, v.Result.Summary)
		}
		upstream.mu.Lock()
		if upstream.patches != 0 || upstream.dryRuns == 0 {
			t.Fatal("preparation mutated target")
		}
		upstream.mu.Unlock()
		p, e = api.ProposeOperation(ctx, rand.Text(), "run", 1, "native-apply", "kubectl annotate deployment/api -n prod purpose=diagnostic", p.ExecutionID)
		must(e)
		approve(p)
		v = wait(p)
		if v.Status != "succeeded" {
			t.Fatalf("native apply %s %s", v.Status, v.Result.Summary)
		}
		upstream.mu.Lock()
		if upstream.patches != 1 {
			t.Fatal("native dispatch count", upstream.patches)
		}
		upstream.mu.Unlock()
	} else {
		t.Log("native binary unavailable; native command acceptance remains unverified")
	}
	// Durable creation proposal and atomic POST, including same-name race.
	manifest := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"prod","name":"created"},"data":{"safe":"value"}}`
	prepared, e := api.ProposeCreate(ctx, rand.Text(), "run", 1, "create-validate", operationplan.CreateQuery{Mode: "dry_run", Manifest: manifest})
	must(e)
	v := wait(prepared)
	if v.Status != "succeeded" {
		t.Fatalf("create dryrun %s %s", v.Status, v.Result.Summary)
	}
	p, e := api.ProposeCreate(ctx, rand.Text(), "run", 1, "create-apply", operationplan.CreateQuery{Mode: "apply", ProposalID: prepared.ExecutionID})
	must(e)
	approve(p)
	v = wait(p)
	if v.Status != "succeeded" {
		t.Fatalf("create apply %s %s", v.Status, v.Result.Summary)
	}
	// Each key gets its own live consent and one recipient process.
	var secrets []controlclient.RunExecutionProposal
	for i, key := range []string{"token", "other"} {
		p, e := api.ProposeSecret(ctx, rand.Text(), "run", 1, fmt.Sprintf("group.secret-read.%d", i), "get_secret_value", secretread.Query{Namespace: "prod", Name: "private", Keys: []string{key}, Operation: "read", ExposeToModel: true, Reason: "diagnose failing connection"})
		must(e)
		secrets = append(secrets, p)
	}
	for _, p := range secrets {
		a, e := db.(store.TaskApprovalStore).GetApproval(ctx, p.ApprovalID)
		must(e)
		if a.Status != "pending" {
			t.Fatal("next key expired prior consent", a.Status)
		}
		approve(p)
	}
	upstream.mu.Lock()
	before := upstream.secretReads
	upstream.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	upstream.mu.Lock()
	if upstream.secretReads != before {
		t.Fatal("Secret read before receiving process")
	}
	upstream.mu.Unlock()
	for _, p := range secrets {
		private, public, e := secretread.NewReceiver()
		must(e)
		_, e = api.SecretConsumer(ctx, "run", 1, p.ExecutionID, public, false)
		must(e)
		v = wait(p)
		if v.Status != "succeeded" {
			t.Fatalf("Secret read %s %s", v.Status, v.Result.Summary)
		}
		if strings.Contains(string(v.Result.Summary), "private-value") {
			t.Fatal("plaintext in execution result")
		}
		d, e := api.SecretConsumer(ctx, "run", 1, p.ExecutionID, public, true)
		must(e)
		result, e := secretread.Open(private, public, p.SpecDigest, d.Ciphertext, *d.Result)
		clear(private[:])
		must(e)
		if result.ModelOnly == nil {
			t.Fatal("missing current model value")
		}
		if _, e = api.SecretConsumer(ctx, "run", 1, p.ExecutionID, public, true); e == nil {
			t.Fatal("Secret delivery replay accepted")
		}
	}
	// Metadata never needs a recipient or approval.
	info, e := api.ProposeSecret(ctx, rand.Text(), "run", 1, "secret-info", "get_secret_info", secretread.Query{Namespace: "prod", Name: "private"})
	must(e)
	v = wait(info)
	if v.Status != "succeeded" || strings.Contains(string(v.Result.Summary), "private-value") {
		t.Fatal("Secret metadata projection failed", v.Status)
	}
	// Creation input uses the existing secret widget and only sealed storage.
	manifest = `{"apiVersion":"v1","kind":"Secret","metadata":{"namespace":"prod","name":"created-secret"},"type":"Opaque","stringData":{"token":"$ASK","generated":"$GENERATE"}}`
	prepared, e = api.ProposeCreate(ctx, rand.Text(), "run", 1, "secret-create-validate", operationplan.CreateQuery{Mode: "dry_run", Manifest: manifest})
	must(e)
	v = wait(prepared)
	if v.Status != "succeeded" {
		t.Fatalf("Secret creation dryrun %s %s", v.Status, v.Result.Summary)
	}
	p, e = api.ProposeCreate(ctx, rand.Text(), "run", 1, "secret-create-apply", operationplan.CreateQuery{Mode: "apply", ProposalID: prepared.ExecutionID})
	must(e)
	inputs := db.(store.CreateInputStore)
	inputID := store.CreateInputID(p.ExecutionID, "prod/created-secret/token")
	input, e := inputs.ReadCreateInput(ctx, "session", user.ID, inputID)
	must(e)
	events, e := db.(store.ChatStore).ChatEventsAfter(ctx, "session", 0, 100)
	must(e)
	var revision uint64
	for _, event := range events {
		raw, _ := json.Marshal(event)
		var envelope struct {
			Data struct {
				Interaction struct {
					ID       string `json:"interaction_id"`
					Revision uint64 `json:"revision"`
				} `json:"interaction"`
			} `json:"data"`
		}
		json.Unmarshal(raw, &envelope)
		if envelope.Data.Interaction.ID == inputID {
			revision = envelope.Data.Interaction.Revision
		}
	}
	if revision == 0 {
		t.Fatal("missing secret input card")
	}
	plain, _ := json.Marshal(map[string]string{"executionId": input.ExecutionID, "identity": input.Identity(), "value": "user-created-private-value"})
	sealed, e := cipher.Encrypt(plain)
	clear(plain)
	must(e)
	must(inputs.SubmitCreateInput(ctx, "session", user.ID, inputID, revision, sealed))
	approve(p)
	v = wait(p)
	if v.Status != "succeeded" || strings.Contains(string(v.Result.Summary), "user-created-private-value") {
		t.Fatalf("Secret creation %s %s", v.Status, v.Result.Summary)
	}
	// Explicit reveal uses a different route and an independently rechecked ticket.
	login, e := auth.New(db.Users(), db.Roles()).Login(ctx, "admin", "test-only-password")
	must(e)
	ticket := model.SecretRevealTicket{ID: "reveal-" + rand.Text(), SessionID: "session", ActorID: user.ID, SessionHash: auth.TokenHash(login.Token), ClusterID: "cluster", Namespace: "prod", Name: "private", Keys: []string{"token"}, CredentialVersion: "version", ExpiresAt: time.Now().Add(20 * time.Second)}
	must(db.(store.SecretRevealStore).CreateSecretReveal(ctx, ticket))
	leaf, key := f.issue(t, "spiffe://test.internal/api/api/api1", time.Now().Add(time.Hour))
	client := *gateway.Client()
	transport := client.Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}}
	client.Transport = transport
	raw, _ := json.Marshal(map[string]string{"ticketId": ticket.ID})
	req, _ := http.NewRequestWithContext(ctx, "POST", gateway.URL+"/gateway/v1/secret-reveal", strings.NewReader(string(raw)))
	response, e := client.Do(req)
	must(e)
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !strings.Contains(string(body), base64.StdEncoding.EncodeToString([]byte("fixture-current-only-private-value"))) {
		t.Fatalf("reveal %d %s", response.StatusCode, body)
	}
	req, _ = http.NewRequestWithContext(ctx, "POST", gateway.URL+"/gateway/v1/secret-reveal", strings.NewReader(string(raw)))
	response, e = client.Do(req)
	must(e)
	response.Body.Close()
	if response.StatusCode == 200 {
		t.Fatal("reveal ticket replay")
	}
	_ = runtimeHTTP
}
