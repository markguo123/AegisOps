package gatewayresolver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
)

func operationAdmission(b Binding, request *http.Request) (executioncontrol.DispatchAdmission, error) {
	var raw []byte
	var err error
	if request.Body != nil {
		raw, err = io.ReadAll(io.LimitReader(request.Body, (256<<10)+1))
		request.Body.Close()
	}
	if err != nil || len(raw) > 256<<10 {
		return executioncontrol.DispatchAdmission{}, ErrDenied
	}
	request.Body = io.NopCloser(bytes.NewReader(raw))
	request.ContentLength = int64(len(raw))
	request.GetBody = nil
	planned := model.OperationRequest{Method: request.Method, URI: request.URL.RequestURI(), ContentType: request.Header.Get("Content-Type"), Body: string(raw)}
	digest := operationplan.Digest(planned)
	return executioncontrol.DispatchAdmission{TargetRequest: executioncontrol.TargetRequest{Operation: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: request.Method, Path: planned.URI, Ordinal: b.Ordinal, RequestDigest: digest}, PermitID: b.PermitID, DispatchID: b.DispatchID, BodyDigest: digest}, nil
}

func (r Resolver) authorizeOperation(ctx context.Context, b Binding, request *http.Request) (*executioncontrol.TargetDecision, error) {
	if b.StructuredRead || b.ScanRead || b.RequestSetVersion != 0 || request == nil || request.URL == nil || request.URL.IsAbs() || request.URL.RawPath != "" || request.Header.Get("Upgrade") != "" || len(request.TransferEncoding) != 0 {
		return nil, ErrDenied
	}
	input, err := operationAdmission(b, request)
	if err != nil {
		return nil, err
	}
	decision, err := r.Authority.Authorize(ctx, b.LeaseID, input.TargetRequest)
	if err != nil {
		return nil, err
	}
	c := decision.Constraints
	if c.Operation == nil || c.Operation.ClusterID != b.ClusterID || c.SpecDigest != b.SpecDigest || c.ClaimGeneration != b.Generation || c.WorkerID == "" || c.ActorID == "" || c.CredentialVersion == "" {
		return nil, ErrDenied
	}
	if _, err := c.Operation.Check(request.Method, request.URL.RequestURI()); err != nil {
		return nil, ErrDenied
	}
	return decision, nil
}

func operationRewrite(decision *executioncontrol.TargetDecision) func(*http.Request) error {
	if decision.Constraints.Operation == nil || !decision.Constraints.Operation.Prepare {
		return nil
	}
	return func(request *http.Request) error {
		if request.Method != "GET" {
			query := request.URL.Query()
			query.Set("dryRun", "All")
			request.URL.RawQuery = query.Encode()
		}
		return nil
	}
}

func (r Resolver) revalidateOperation(ctx context.Context, b Binding, request *http.Request, decision *executioncontrol.TargetDecision) error {
	input := executioncontrol.TargetRequest{Operation: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: request.Method, Path: request.URL.RequestURI(), Ordinal: b.Ordinal}
	if !decision.Constraints.Operation.Prepare && request.Method != "GET" {
		if b.Ordinal < 0 || b.Ordinal >= len(decision.Constraints.Operation.Requests) {
			return ErrDenied
		}
		input.RequestDigest = operationplan.Digest(decision.Constraints.Operation.Requests[b.Ordinal])
	}
	_, err := r.Authority.Authorize(ctx, b.LeaseID, input)
	return err
}

func (r Resolver) operationResponse(b Binding, decision *executioncontrol.TargetDecision, next func(*http.Response) error) func(*http.Response) error {
	if b.Operation && decision.Constraints.Operation != nil && decision.Constraints.Operation.Create != nil {
		next = createResponseProjector
	}
	if !b.Operation || decision.Constraints.Operation == nil || decision.Constraints.Operation.Prepare || b.Ordinal < 0 {
		return next
	}
	return func(response *http.Response) error {
		if response.Request.Method == "GET" {
			if next != nil {
				return next(response)
			}
			return nil
		}
		target := decision.Constraints.Operation
		if b.Ordinal >= len(target.Requests) {
			return ErrDenied
		}
		planned := target.Requests[b.Ordinal]
		digest := operationplan.Digest(planned)
		input := executioncontrol.DispatchAdmission{TargetRequest: executioncontrol.TargetRequest{Operation: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: planned.Method, Path: planned.URI, Ordinal: b.Ordinal, RequestDigest: digest}, PermitID: b.PermitID, DispatchID: b.DispatchID, BodyDigest: digest, Completed: true, Succeeded: response.StatusCode >= 200 && response.StatusCode < 300}
		if _, err := r.Authority.Admit(response.Request.Context(), b.LeaseID, input); err != nil {
			return errors.New("operation completion could not be recorded")
		}
		if next != nil {
			return next(response)
		}
		return nil
	}
}
