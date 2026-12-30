package executionworker

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func TestBoundedDescribeOnlyReadsExactPrimary(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "found", true: "missing"}[missing], func(t *testing.T) {
			calls := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.RequestURI() != "/gateway/v1/clusters/prod/api/v1/namespaces/prod/pods/api" {
					t.Errorf("unexpected dependency: %s %s", r.Method, r.URL)
				}
				if missing {
					w.WriteHeader(404)
					return
				}
				io.WriteString(w, `{"kind":"Pod","metadata":{"name":"api","namespace":"prod","uid":"pod-uid","resourceVersion":"8","annotations":{"password":"private-annotation"}},"spec":{"containers":[{"env":[{"name":"PASSWORD","value":"private-env"}]}]},"status":{"phase":"Running"}}`)
			}))
			defer server.Close()
			spec, _ := frozenKubectlReadExecutionSpec(t, "kubectl describe pod api -n prod")
			read, err := decodeKubectlRead(spec)
			if err != nil {
				t.Fatal(err)
			}
			outcome, err := dispatchBoundedDescribe(t.Context(), &rest.Config{Host: server.URL + "/gateway/v1/clusters/prod", TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}}, read)
			if err != nil || calls != 1 || !outcome.Confirmed || outcome.ExitCode == nil {
				t.Fatalf("unconfirmed primary: %+v %v calls=%d", outcome, err, calls)
			}
			if missing {
				if *outcome.ExitCode == 0 {
					t.Fatal("missing primary succeeded")
				}
				return
			}
			if !strings.Contains(outcome.Stdout, `"partial":true`) || !strings.Contains(outcome.OutputNote, "未查全") || strings.Contains(outcome.Stdout, "private-") {
				t.Fatalf("unsafe or overclaimed describe: %+v", outcome)
			}
		})
	}
}
