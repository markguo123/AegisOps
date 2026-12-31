package k8sgateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClusterRoutingObservationsAndExec(t *testing.T) {
	for _, tc := range []struct {
		name, observe, upgrade string
		want                   int
	}{
		{"observation", "1", "", 204},
		{"exec", "", "websocket", 418},
		{"forged upgrade", "1", "websocket", 418},
		{"ordinary exec", "", "", 418},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := ClusterHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) }), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
			r := httptest.NewRequest("GET", "/gateway/v1/clusters/c/api/v1/namespaces/n/pods/p/exec", nil)
			r.Header.Set("X-AegisOps-Observe-Exec", tc.observe)
			r.Header.Set("Upgrade", tc.upgrade)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("route status=%d want=%d", w.Code, tc.want)
			}
		})
	}
}
