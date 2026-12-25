package executionworker

import (
	"context"
	"database/sql"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

type streamTestAuthority struct {
	access k8sgateway.ExecProxyAccess
}

func (a streamTestAuthority) AuthorizeExec(*http.Request) (k8sgateway.ExecProxyAccess, error) {
	return a.access, nil
}

func TestKubectlDispatchThroughGatewayReturnsOutput(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/prod/pods/api/exec" || strings.Join(r.URL.Query()["command"], " ") != "ps -ef" {
			http.Error(w, "unexpected exec target", http.StatusBadRequest)
			return
		}
		if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
			return
		}
		type openedStream struct {
			stream httpstream.Stream
			ready  <-chan struct{}
		}
		opened := make(chan openedStream, 3)
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, ready <-chan struct{}) error {
			opened <- openedStream{stream: s, ready: ready}
			return nil
		})
		if conn == nil {
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		streams := make(map[string]httpstream.Stream)
		for range 3 {
			select {
			case item := <-opened:
				select {
				case <-item.ready:
					streams[item.stream.Headers().Get("streamType")] = item.stream
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
		if streams["stdout"] == nil || streams["stderr"] == nil || streams["error"] == nil {
			return
		}
		_, _ = io.WriteString(streams["stdout"], "diagnostic output")
		_, _ = io.WriteString(streams["stderr"], "Authorization: Bearer secret-value")
		_, _ = io.WriteString(streams["error"], `{"status":"Success"}`)
		for _, stream := range streams {
			_ = stream.Close()
		}
	}))
	defer upstream.Close()

	var admissions atomic.Int32
	gateway := httptest.NewTLSServer(k8sgateway.ExecProxy{
		Streams: k8sgateway.NewStreamRegistry(),
		Authority: streamTestAuthority{access: k8sgateway.ExecProxyAccess{
			LeaseID: "lease", ClusterID: "cluster", Namespace: "prod", Pod: "api", PodUID: "pod-uid",
			Container: "app", ContainerID: "containerd://app", ArgvDigest: cmdplan.ArgvDigest([]string{"ps", "-ef"}),
			ExpiresAt: time.Now().Add(time.Minute), Config: &rest.Config{Host: upstream.URL},
			Validate: func(context.Context) error { return nil },
			Admit:    func(context.Context) error { admissions.Add(1); return nil },
		}},
	})
	defer gateway.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	dispatcher := ClusterDispatcher{Gateway: func(context.Context) (*rest.Config, error) {
		return &rest.Config{Host: gateway.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}, nil
	}}
	request := DispatchRequest{Claim: podExecClaim(), Permit: store.ExecutionPermit{
		ExecutionID: "execution", SpecDigest: "digest", ClaimGeneration: 2,
		PermitID: "permit", TargetLeaseRef: "lease", DispatchID: "dispatch",
		ConsumedAt: sql.NullTime{Time: time.Now(), Valid: true},
	}}
	result, err := dispatcher.Dispatch(context.Background(), request)
	if err != nil || !result.Confirmed || result.ExitCode == nil || *result.ExitCode != 0 || admissions.Load() != 1 {
		t.Fatalf("unexpected dispatch result: %+v err=%v admissions=%d", result, err, admissions.Load())
	}
	summary := makeResult("dispatch", result, nil).Summary
	if !strings.Contains(summary, "diagnostic output") || strings.Contains(summary, "secret-value") {
		t.Fatalf("unexpected stored output: %s", summary)
	}
}
