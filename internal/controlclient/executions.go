package controlclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

const responseLimit = 2 << 20

const MaxResultRequestBytes = 512 << 10

var ErrResultOutputLimit = errors.New("execution result exceeds output limit")

type Client struct {
	origin url.URL
	http   http.Client
}

// New uses the caller's workload-authenticated client and confines requests
// to one HTTPS origin.
func New(origin string, transport *http.Client) (*Client, error) {
	endpoint, err := url.Parse(origin)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" || endpoint.RawPath != "" ||
		endpoint.Path != "" && endpoint.Path != "/" || transport == nil {
		return nil, errors.New("invalid internal API origin or transport")
	}
	client := *transport
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{origin: *endpoint, http: client}, nil
}

type APIError struct {
	Status    int
	Code      string
	Retryable bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("internal API returned HTTP %d (%s)", e.Status, e.Code)
}

type Capability struct {
	ToolName    string `json:"toolName"`
	ToolVersion string `json:"toolVersion"`
}

type ExecutionClaim struct {
	ExecutionSpec   json.RawMessage `json:"executionSpec"`
	ClaimGeneration int64           `json:"claimGeneration"`
	LeaseUntil      time.Time       `json:"leaseUntil"`
	Revision        int64           `json:"revision"`
	Recovery        bool            `json:"recovery"`
	DispatchID      string          `json:"dispatchId"`
}

type Lease struct {
	LeaseUntil      time.Time `json:"leaseUntil"`
	CancelRequested bool      `json:"cancelRequested"`
}

// Claim uses a stable key supplied by the caller for an ambiguous request.
// An empty response is a completed poll. A subsequent poll uses a new key.
func (c *Client) Claim(ctx context.Context, key, instance, executorType string, capabilities []Capability, waitSeconds int) (*ExecutionClaim, error) {
	if !workloadidentity.Identifier(instance) || len(capabilities) == 0 || waitSeconds < 0 || waitSeconds > 20 {
		return nil, errors.New("invalid execution claim request")
	}
	switch executorType {
	case "cluster_tool", "sandbox", "host":
	default:
		return nil, errors.New("invalid executor type")
	}
	body := struct {
		Instance     string       `json:"workerId"`
		ExecutorType string       `json:"executorType"`
		Capabilities []Capability `json:"capabilities"`
		WaitSeconds  int          `json:"waitSeconds"`
	}{instance, executorType, capabilities, waitSeconds}
	var claim ExecutionClaim
	status, err := c.post(ctx, "/internal/v1/executions/claims", key, body, &claim)
	if err != nil || status == http.StatusNoContent {
		return nil, err
	}
	if status != http.StatusOK || claim.ClaimGeneration <= 0 || claim.LeaseUntil.IsZero() ||
		!strings.HasPrefix(strings.TrimSpace(string(claim.ExecutionSpec)), "{") {
		return nil, errors.New("invalid execution claim receipt")
	}
	return &claim, nil
}

func (c *Client) Renew(ctx context.Context, key, executionID string, generation int64) (Lease, error) {
	var lease Lease
	if !workloadidentity.Identifier(executionID) || generation <= 0 {
		return lease, errors.New("invalid execution lease binding")
	}
	status, err := c.post(ctx, "/internal/v1/executions/"+executionID+"/lease", key, struct {
		Generation int64 `json:"claimGeneration"`
	}{generation}, &lease)
	if err != nil {
		return Lease{}, err
	}
	if status != http.StatusOK || lease.LeaseUntil.IsZero() {
		return Lease{}, errors.New("invalid execution lease receipt")
	}
	return lease, nil
}

func (c *Client) post(ctx context.Context, path, key string, body, out any) (int, error) {
	return c.requestJSON(ctx, http.MethodPost, path, "", key, body, out)
}

func (c *Client) requestJSON(ctx context.Context, method, path, query, key string, body, out any) (int, error) {
	if !workloadidentity.Identifier(key) {
		return 0, errors.New("invalid internal API request key")
	}
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(payload)
	}
	endpoint := c.origin
	endpoint.Path, endpoint.RawQuery = path, query
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Request-ID", key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return res.StatusCode, nil
	}
	if res.StatusCode != http.StatusOK {
		failure := &APIError{Status: res.StatusCode}
		var envelope struct {
			Error struct {
				Code      string
				Retryable bool
			}
		}
		if json.NewDecoder(io.LimitReader(res.Body, responseLimit)).Decode(&envelope) == nil {
			if workloadidentity.Identifier(envelope.Error.Code) {
				failure.Code = envelope.Error.Code
			}
			failure.Retryable = envelope.Error.Retryable
		}
		return res.StatusCode, failure
	}
	envelope := struct {
		Data any `json:"data"`
	}{Data: out}
	if err := json.NewDecoder(io.LimitReader(res.Body, responseLimit)).Decode(&envelope); err != nil {
		return res.StatusCode, fmt.Errorf("decode internal API receipt: %w", err)
	}
	return res.StatusCode, nil
}

type StartPermit struct {
	PermitID       string    `json:"permitId"`
	ExpiresAt      time.Time `json:"expiresAt"`
	TargetLeaseRef string    `json:"targetLeaseRef"`
}

func (c *Client) IssueStartPermit(ctx context.Context, key, executionID string, generation int64, digest string) (StartPermit, error) {
	if !workloadidentity.Identifier(executionID) || generation <= 0 || strings.TrimSpace(digest) == "" {
		return StartPermit{}, errors.New("invalid start permit binding")
	}
	body := struct {
		Generation int64  `json:"claimGeneration"`
		Digest     string `json:"specDigest"`
	}{generation, digest}
	var permit StartPermit
	status, err := c.post(ctx, "/internal/v1/executions/"+executionID+"/start-permits", key, body, &permit)
	if err != nil {
		return StartPermit{}, err
	}
	if status != http.StatusOK || !workloadidentity.Identifier(permit.PermitID) ||
		!workloadidentity.Identifier(permit.TargetLeaseRef) || permit.ExpiresAt.IsZero() {
		return StartPermit{}, errors.New("invalid start permit receipt")
	}
	return permit, nil
}

type ConsumedPermit struct {
	PermitID   string    `json:"permitId"`
	DispatchID string    `json:"dispatchId"`
	ConsumedAt time.Time `json:"consumedAt"`
}

func (c *Client) ConsumeStartPermit(ctx context.Context, key, executionID, permitID, dispatchID string, generation int64, digest string) (ConsumedPermit, error) {
	if !workloadidentity.Identifier(executionID) || !workloadidentity.Identifier(permitID) ||
		!workloadidentity.Identifier(dispatchID) || generation <= 0 || strings.TrimSpace(digest) == "" {
		return ConsumedPermit{}, errors.New("invalid start permit consumption binding")
	}
	body := struct {
		ExecutionID string `json:"executionId"`
		Generation  int64  `json:"claimGeneration"`
		Digest      string `json:"specDigest"`
		DispatchID  string `json:"dispatchId"`
	}{executionID, generation, digest, dispatchID}
	var consumed ConsumedPermit
	status, err := c.post(ctx, "/internal/v1/start-permits/"+permitID+"/consume", key, body, &consumed)
	if err != nil {
		return ConsumedPermit{}, err
	}
	if status != http.StatusOK || consumed.PermitID != permitID || consumed.DispatchID != dispatchID || consumed.ConsumedAt.IsZero() {
		return ConsumedPermit{}, errors.New("invalid start permit consumption receipt")
	}
	return consumed, nil
}

type Observation struct {
	ObservedAt time.Time `json:"observedAt"`
	Source     string    `json:"source"`
}

func (c *Client) Started(ctx context.Context, key, executionID string, generation int64, permitID, dispatchID string) error {
	if !workloadidentity.Identifier(permitID) || !workloadidentity.Identifier(dispatchID) {
		return errors.New("invalid execution start receipt binding")
	}
	return c.executionCommand(ctx, key, executionID, generation, "started", struct {
		Generation int64  `json:"claimGeneration"`
		PermitID   string `json:"permitId"`
		DispatchID string `json:"dispatchId"`
	}{generation, permitID, dispatchID})
}

type Result struct {
	Generation   int64           `json:"claimGeneration"`
	ID           string          `json:"resultId"`
	Status       string          `json:"status"`
	Summary      json.RawMessage `json:"summary"`
	EvidenceRefs []string        `json:"evidenceRefs"`
	OutputRef    string          `json:"outputRef,omitempty"`
}

func (c *Client) Result(ctx context.Context, key, executionID string, result Result) error {
	if !workloadidentity.Identifier(result.ID) || !json.Valid(result.Summary) {
		return errors.New("invalid execution result binding")
	}
	if err := ValidateResultSize(result); err != nil {
		return err
	}
	return c.executionCommand(ctx, key, executionID, result.Generation, "results", result)
}

// ValidateResultSize measures the actual JSON envelope, including escaping.
func ValidateResultSize(result Result) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if len(raw) > MaxResultRequestBytes {
		return ErrResultOutputLimit
	}
	return nil
}

func (c *Client) Reconcile(ctx context.Context, key, executionID string, generation int64, dispatchID, conclusion string, observations []Observation, evidence []string) error {
	if !workloadidentity.Identifier(dispatchID) || len(observations) == 0 {
		return errors.New("invalid reconciliation binding")
	}
	return c.executionCommand(ctx, key, executionID, generation, "reconciliation", struct {
		Generation   int64         `json:"claimGeneration"`
		DispatchID   string        `json:"dispatchId"`
		Conclusion   string        `json:"conclusion"`
		Observations []Observation `json:"observations"`
		Evidence     []string      `json:"evidenceRefs"`
	}{generation, dispatchID, conclusion, observations, evidence})
}

func (c *Client) executionCommand(ctx context.Context, key, id string, generation int64, suffix string, body any) error {
	if !workloadidentity.Identifier(id) || generation <= 0 {
		return errors.New("invalid execution claim binding")
	}
	var receipt struct {
		Status   string `json:"status"`
		Revision int64  `json:"revision"`
	}
	status, err := c.post(ctx, "/internal/v1/executions/"+id+"/"+suffix, key, body, &receipt)
	if err != nil {
		return err
	}
	if status != http.StatusOK || receipt.Status == "" || receipt.Revision <= 0 {
		return errors.New("invalid execution command receipt")
	}
	return nil
}
