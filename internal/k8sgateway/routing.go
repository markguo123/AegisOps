package k8sgateway

import (
	"net/http"
	"strings"
)

// ClusterHandler routes observation requests to the resource resolver, which
// validates their method, identity, lease and target without opening exec.
func ClusterHandler(exec, resource http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if resource != nil && r.Header.Get("X-AegisOps-Observe-Exec") == "1" && r.Header.Get("Upgrade") == "" {
			resource.ServeHTTP(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/exec") || r.Header.Get("Upgrade") != "" || resource == nil {
			exec.ServeHTTP(w, r)
			return
		}
		resource.ServeHTTP(w, r)
	})
}
