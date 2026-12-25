package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/service"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

func TestAccessRequestsHTTP(t *testing.T) {
	c := newClusterServer(t, nil)
	token := createRoleUser(t, c.store, c.authSvc, "user", "applicant", "password-123")
	other := createRoleUser(t, c.store, c.authSvc, "user", "outsider", "password-123")
	post := func(body, key string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", c.ts.URL+"/api/v1/access-requests", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	valid := `{"clusterName":"unknown-cluster","namespace":"orders","capabilities":["operate"],"durationDays":7,"reason":"diagnose"}`
	for _, body := range []string{strings.Replace(valid, `"reason":"diagnose"`, `"reason":"diagnose","applicantId":"outsider"`, 1), strings.Replace(valid, `"reason":"diagnose"`, `"reason":"diagnose","clusterId":"hidden"`, 1), strings.Replace(valid, `["operate"]`, `["destroy"]`, 1), valid + ` {}`} {
		status, raw := post(body, "strict-body-key")
		if status != 400 {
			t.Fatalf("accepted injected body: %d %s", status, raw)
		}
	}
	status, raw := post(valid, "")
	if status != 400 {
		t.Fatalf("missing key: %d %s", status, raw)
	}
	status, raw = post(valid, "browser-idempotency-key")
	if status != 200 {
		t.Fatalf("submit: %d %s", status, raw)
	}
	var env struct {
		Data store.AccessRequest `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatal(err)
	}
	if env.Data.Status != store.RequestPendingLocation || strings.Join(env.Data.Actions, ",") != "read,operate" {
		t.Fatalf("wrong accepted scope: %s", raw)
	}
	_, duplicate := post(valid, "browser-idempotency-key")
	var env2 struct {
		Data store.AccessRequest `json:"data"`
	}
	_ = json.Unmarshal([]byte(duplicate), &env2)
	if env.Data.ID != env2.Data.ID {
		t.Fatal("duplicate submission")
	}
	for _, path := range []string{"/api/v1/me/access-requests/" + env.Data.ID, "/api/v1/me/access-requests/not-found"} {
		resp, raw := c.do(t, "GET", path, other, "")
		if resp.StatusCode != 404 {
			t.Fatalf("visibility: %d %s", resp.StatusCode, raw)
		}
	}
	resp, raw := c.do(t, "GET", "/api/v1/me/access", token, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, `"data":[]`) {
		t.Fatalf("zero grant access: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "POST", "/api/v1/me/access-requests/"+env.Data.ID+"/actions", token, `{"action":"withdraw","expectedVersion":1}`)
	if resp.StatusCode != 200 {
		t.Fatalf("withdraw: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "POST", "/api/v1/me/access-requests/"+env.Data.ID+"/actions", token, `{"action":"withdraw","expectedVersion":1}`)
	if resp.StatusCode != 409 {
		t.Fatalf("stale action: %d %s", resp.StatusCode, raw)
	}
}

func TestSelfServiceDisabledKeepsHistory(t *testing.T) {
	c := newClusterServer(t, nil)
	token := createRoleUser(t, c.store, c.authSvc, "user", "disabled-applicant", "password-123")
	r, err := c.store.AccessRequests().Submit(context.Background(), "u-disabled-applicant", "disabled-request-key", store.AccessRequestInput{Application: "payments", Capabilities: []string{"diagnose"}, DurationDays: 7, Reason: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithAuth(nil, c.authSvc).WithAccessRequests(service.NewAccessRequests(c.store)).WithAccessCatalog(service.NewAccessCatalog(c.store)).WithSelfServiceEnabled(false).Handler()
	for _, route := range []struct{ method, path string }{{"POST", "/api/v1/access-requests"}, {"POST", "/api/v1/me/access-requests/" + r.ID + "/actions"}, {"POST", "/api/v1/access-requests/" + r.ID + "/decisions"}} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatalf("write enabled %s: %d %s", route.path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/v1/me/access-requests/" + r.ID, "/api/v1/me/access-notifications", "/api/v1/me/access", "/api/v1/me/capabilities"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("read unavailable %s: %d %s", path, w.Code, w.Body.String())
		}
		if path == "/api/v1/me/capabilities" && !strings.Contains(w.Body.String(), `"requestsEnabled":false`) {
			t.Fatalf("switch not disclosed: %s", w.Body.String())
		}
	}
}

func TestAccessRequestReviewHTTPDisclosure(t *testing.T) {
	c := newClusterServer(t, nil)
	ctx := context.Background()
	owner := createRoleUser(t, c.store, c.authSvc, "user", "review-applicant", "password-123")
	outsider := createRoleUser(t, c.store, c.authSvc, "user", "review-outsider", "password-123")
	admin := c.adminToken(t)
	if err := c.store.Clusters().Create(ctx, &store.Cluster{ID: "private-binding", Name: "hidden-asset-name"}); err != nil {
		t.Fatal(err)
	}
	r, err := c.store.AccessRequests().Submit(ctx, "u-review-applicant", "http-review-submit", store.AccessRequestInput{Application: "payments", Capabilities: []string{"diagnose"}, DurationDays: 7, Reason: "diagnose"})
	if err != nil {
		t.Fatal(err)
	}
	resp, raw := c.do(t, "GET", "/api/v1/access-requests/"+r.ID, outsider, "")
	if resp.StatusCode != 404 {
		t.Fatalf("review leak: %d %s", resp.StatusCode, raw)
	}
	post := func(body, key string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", c.ts.URL+"/api/v1/access-requests/"+r.ID+"/decisions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+admin)
		req.Header.Set("Idempotency-Key", key)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		bytes, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(bytes)
	}
	status, raw := post(`{"action":"resolve","expectedVersion":1,"clusterId":"private-binding","publicName":"Public target","namespace":"orders","note":"请确认"}`, "resolve-http-key")
	if status != 200 {
		t.Fatalf("resolve: %d %s", status, raw)
	}
	resp, raw = c.do(t, "GET", "/api/v1/me/access-requests/"+r.ID, owner, "")
	if resp.StatusCode != 200 || strings.Contains(raw, "private-binding") || strings.Contains(raw, "hidden-asset-name") || !strings.Contains(raw, "Public target") {
		t.Fatalf("pending target disclosure: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "POST", "/api/v1/me/access-requests/"+r.ID+"/actions", owner, `{"action":"confirm","expectedVersion":2}`)
	if resp.StatusCode != 200 {
		t.Fatalf("confirm: %d %s", resp.StatusCode, raw)
	}
	status, raw = post(`{"action":"approve","expectedVersion":3,"capabilities":["diagnose"],"durationDays":7,"note":"批准"}`, "approve-http-key")
	if status != 200 {
		t.Fatalf("approve: %d %s", status, raw)
	}
	resp, raw = c.do(t, "GET", "/api/v1/me/access", owner, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, "private-binding") || !strings.Contains(raw, "diagnose") {
		t.Fatalf("approved access missing: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "GET", "/api/v1/me/access-notifications", owner, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, "approve") {
		t.Fatalf("notification: %d %s", resp.StatusCode, raw)
	}
	resp, raw = c.do(t, "GET", "/api/v1/access-requests?view=all&status=approved&q=review-applicant", admin, "")
	if resp.StatusCode != 200 || !strings.Contains(raw, `"status":"approved"`) || !strings.Contains(raw, `"username":"review-applicant"`) {
		t.Fatalf("history search: %d %s", resp.StatusCode, raw)
	}
	for _, query := range []string{"view=all&status=unknown", "view=all&from=not-a-date"} {
		resp, raw = c.do(t, "GET", "/api/v1/access-requests?"+query, admin, "")
		if resp.StatusCode != 400 {
			t.Fatalf("invalid history filter accepted %q: %d %s", query, resp.StatusCode, raw)
		}
	}
}
