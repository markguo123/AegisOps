package controlclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExecutionClaimAndRenew(t *testing.T) {
	claims := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Idempotency-Key") != r.Header.Get("X-Request-ID") {
			t.Error("incorrect internal request headers or method")
		}
		switch r.URL.Path {
		case "/internal/v1/executions/claims":
			claims++
			var body struct {
				WorkerID     string
				ExecutorType string
				Capabilities []Capability
				WaitSeconds  int
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				body.WorkerID != "executor-1" || body.ExecutorType != "cluster_tool" ||
				len(body.Capabilities) != 1 || body.Capabilities[0].ToolVersion != "1" || body.WaitSeconds != 20 {
				t.Errorf("invalid claim body: %+v, %v", body, err)
			}
			if claims == 1 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if r.Header.Get("Idempotency-Key") != "claim-2" {
				t.Error("idempotency key changed")
			}
			_, _ = w.Write([]byte(`{"data":{"claimGeneration":7,"leaseUntil":"2026-12-26T12:00:00Z","revision":3,"recovery":true,"dispatchId":"attempt","executionSpec":{"executionId":"execution"}}}`))
		case "/internal/v1/executions/execution/lease":
			var body struct{ ClaimGeneration int64 }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ClaimGeneration != 7 {
				t.Errorf("invalid renewal: %+v %v", body, err)
			}
			_, _ = w.Write([]byte(`{"data":{"leaseUntil":"2026-12-26T12:00:01Z","cancelRequested":true}}`))
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	capabilities := []Capability{{ToolName: "kubectl", ToolVersion: "1"}}
	claim, err := client.Claim(ctx, "claim-1", "executor-1", "cluster_tool", capabilities, 20)
	if err != nil || claim != nil {
		t.Fatalf("empty claim: %+v %v", claim, err)
	}
	claim, err = client.Claim(ctx, "claim-2", "executor-1", "cluster_tool", capabilities, 20)
	if err != nil || claim == nil || claim.ClaimGeneration != 7 || !claim.Recovery || claim.DispatchID != "attempt" {
		t.Fatalf("recovery claim: %+v %v", claim, err)
	}
	lease, err := client.Renew(ctx, "renew-1", "execution", claim.ClaimGeneration)
	if err != nil || !lease.CancelRequested {
		t.Fatalf("cancellation receipt: %+v %v", lease, err)
	}
}

func TestExecutionClientDoesNotFollowRedirects(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/executions/execution/lease" {
			t.Errorf("followed redirect to %s", r.URL.Path)
		}
		http.Redirect(w, r, "/untrusted", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client, err := New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Renew(context.Background(), "renew", "execution", 1)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusTemporaryRedirect {
		t.Fatalf("expected redirect rejection, got %v", err)
	}
}

func TestStartPermitRejectsMismatchedConsumption(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/v1/executions/execution/start-permits":
			_, _ = w.Write([]byte(`{"data":{"permitId":"permit","expiresAt":"2026-12-26T12:00:00Z","targetLeaseRef":"lease"}}`))
		case "/internal/v1/start-permits/permit/consume":
			var body struct {
				ExecutionID     string
				ClaimGeneration int64
				SpecDigest      string
				DispatchID      string
			}
			err := json.NewDecoder(r.Body).Decode(&body)
			if err != nil || body.ExecutionID != "execution" || body.ClaimGeneration != 2 || body.SpecDigest != "digest" ||
				body.DispatchID != "dispatch" || r.Header.Get("Idempotency-Key") != "consume" {
				t.Errorf("incorrect fenced consumption: %+v, %v", body, err)
			}
			_, _ = w.Write([]byte(`{"data":{"permitId":"permit","dispatchId":"different","consumedAt":"2026-12-26T12:00:00Z"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := New(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	permit, err := client.IssueStartPermit(context.Background(), "issue", "execution", 2, "digest")
	if err != nil || permit.PermitID != "permit" || permit.TargetLeaseRef != "lease" {
		t.Fatalf("start permit: %+v %v", permit, err)
	}
	if _, err := client.ConsumeStartPermit(context.Background(), "consume", "execution", permit.PermitID, "dispatch", 2, "digest"); err == nil {
		t.Fatal("accepted mismatched dispatch receipt")
	}
}
