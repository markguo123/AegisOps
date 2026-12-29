package gatewayresolver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRequestSetAuthorizeRejectsBeforeAuthority 覆盖 v3 通道的 HTTP 形态卫生：
// 只有单次、无请求体、无升级、可解析为冻结事实的 GET 才会到达 API 复核。
// 这里不构造 mTLS 权威夹具，合法请求以 ErrUnavailable 结束即证明已越过准入。
func TestRequestSetAuthorizeRejectsBeforeAuthority(t *testing.T) {
	resolver := Resolver{}
	binding := Binding{LeaseID: "lease", ExecutionID: "execution", ClusterID: "prod", SpecDigest: "digest", Generation: 1, RequestSetVersion: 1}

	valid := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/prod/pods?limit=500", nil)
	if _, err := resolver.authorize(t.Context(), binding, valid); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("valid read should reach the API authority, got %v", err)
	}

	for _, testCase := range []struct {
		name   string
		method string
		uri    string
		mutate func(*http.Request)
	}{
		{name: "write method", method: http.MethodPost, uri: "/api/v1/namespaces/prod/pods"},
		{name: "update method", method: http.MethodPut, uri: "/api/v1/namespaces/prod/pods/api"},
		{name: "watch query", method: http.MethodGet, uri: "/api/v1/namespaces/prod/pods?limit=500&watch=true"},
		{name: "page over limit", method: http.MethodGet, uri: "/api/v1/namespaces/prod/pods?limit=501"},
		{name: "double slash", method: http.MethodGet, uri: "/api/v1/namespaces/prod//pods?limit=500"},
		{name: "traversal", method: http.MethodGet, uri: "/api/v1/namespaces/prod/../dev/pods?limit=500"},
		{name: "upgrade", method: http.MethodGet, uri: "/api/v1/namespaces/prod/pods?limit=500", mutate: func(r *http.Request) {
			r.Header.Set("Upgrade", "websocket")
		}},
		{name: "request body", method: http.MethodGet, uri: "/api/v1/namespaces/prod/pods?limit=500", mutate: func(r *http.Request) {
			r.Body = http.NoBody
			r.ContentLength = 1
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.uri, nil)
			request.URL.Scheme, request.URL.Host = "", ""
			if testCase.mutate != nil {
				testCase.mutate(request)
			}
			if _, err := resolver.authorize(t.Context(), binding, request); !errors.Is(err, ErrDenied) {
				t.Fatalf("expected denied, got %v", err)
			}
		})
	}
}

// TestRequestSetVersionRouting 确认请求集版本决定解析通道，而不是回退到旧版。
func TestRequestSetVersionRouting(t *testing.T) {
	resolver := Resolver{}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/prod/pods?limit=500", nil)
	legacy := Binding{LeaseID: "lease", ExecutionID: "execution", ClusterID: "prod", SpecDigest: "digest", Generation: 1}
	if _, err := resolver.authorize(t.Context(), legacy, request); !errors.Is(err, ErrDenied) {
		t.Fatalf("legacy channel must not accept a v3 list page, got %v", err)
	}
	v3 := legacy
	v3.RequestSetVersion = 1
	if _, err := resolver.authorize(t.Context(), v3, request); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("v3 channel should parse facts and reach authority, got %v", err)
	}
}

func TestRequestSetRejectsOversizedBody(t *testing.T) {
	resolver := Resolver{}
	binding := Binding{LeaseID: "lease", ExecutionID: "execution", ClusterID: "prod", SpecDigest: "digest", Generation: 1, RequestSetVersion: 1}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/prod/pods?limit=500", strings.NewReader("payload"))
	if _, err := resolver.authorize(t.Context(), binding, request); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected body to be denied, got %v", err)
	}
}
