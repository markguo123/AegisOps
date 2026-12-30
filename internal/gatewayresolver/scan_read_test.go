package gatewayresolver

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestScanSecretMetadataProjection(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://target/api/v1/namespaces/team/secrets", nil)
	response := &http.Response{StatusCode: 200, Request: req, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"SecretList","metadata":{"continue":"cursor"},"items":[{"metadata":{"name":"s","namespace":"team","uid":"uid","annotations":{"private":"sensitive"}},"type":"Opaque","data":{"password":"c2VjcmV0"},"stringData":{"password":"secret"}}]}`))}
	if err := safeScanResponse(response); err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	for _, secret := range []string{"c2VjcmV0", "sensitive", "stringData", "annotations"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("unsafe metadata %s", data)
		}
	}
	if !strings.Contains(string(data), `"password":""`) || !strings.Contains(string(data), `"continue":"cursor"`) {
		t.Fatalf("metadata lost %s", data)
	}
}
