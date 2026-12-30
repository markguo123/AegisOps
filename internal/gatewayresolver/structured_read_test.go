package gatewayresolver

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	"k8s.io/client-go/rest"
)

func TestStructuredLogPodBinding(t *testing.T) {
	var uid atomic.Value
	uid.Store("uid-one")
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/prod/pods/api" {
			t.Error(r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"api","namespace":"prod","uid":"`+uid.Load().(string)+`"},"spec":{"containers":[{"name":"app"},{"name":"sidecar"}]}}`)
	}))
	defer upstream.Close()
	config := &rest.Config{Host: upstream.URL, TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})}}
	target := executionworker.ResourceReadTarget{ClusterID: "cluster", Tool: "get_logs", Query: ktools.RemoteReadQuery{Namespace: "prod", Name: "api", UID: "uid-one", Container: "app"}}
	if err := validateLogPod(t.Context(), config, target); err != nil {
		t.Fatal(err)
	}
	scan := scanread.Target{ClusterID: "cluster", Tool: "scan_cluster", Query: scanread.Query{Namespace: "prod"}, Allowed: []string{"/pods", "/pods/log"}}
	logRequest := httptest.NewRequest("GET", "/api/v1/namespaces/prod/pods/api/log?container=app&limitBytes=65536", nil)
	logRequest.Header.Set("X-AegisOps-Scan-Pod-UID", "uid-one")
	if err := validateScanLog(t.Context(), config, scan, logRequest); err != nil {
		t.Fatal(err)
	}
	logRequest.Header.Set("X-AegisOps-Scan-Pod-UID", "older-uid")
	if err := validateScanLog(t.Context(), config, scan, logRequest); err == nil {
		t.Fatal("scan accepted rebuilt Pod")
	}
	target.Query.Container = ""
	if !errors.Is(validateLogPod(t.Context(), config, target), ErrDenied) {
		t.Fatal("ambiguous container accepted")
	}
	target.Query.Container = "missing"
	if !errors.Is(validateLogPod(t.Context(), config, target), ErrDenied) {
		t.Fatal("unknown container accepted")
	}
	target.Query.Container = "app"
	uid.Store("uid-two")
	if !errors.Is(validateLogPod(t.Context(), config, target), ErrDenied) {
		t.Fatal("rebuilt Pod accepted")
	}
}

func TestStructuredReadRevocationStopsActiveLogResponse(t *testing.T) {
	upstreamDone := make(chan struct{})
	started := make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamDone)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "first line\n")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	var revoked atomic.Bool
	target := k8sgateway.BoundTarget{Config: &rest.Config{Host: upstream.URL, TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw})}}, Validate: func(context.Context) error { return nil }, Authorize: func(*http.Request) error {
		if revoked.Load() {
			return ErrDenied
		}
		return nil
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (Resolver{}).serveStructuredResource(w, r, target) }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/namespaces/prod/pods/api/log", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	<-started
	revoked.Store(true)
	select {
	case <-upstreamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("revocation did not terminate upstream")
	}
}
