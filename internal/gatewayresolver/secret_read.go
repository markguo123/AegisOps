package gatewayresolver

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	reader "github.com/k8s-ai/k8s-ai/internal/kubernetes"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/secretread"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	"io"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"net/http"
	"sync/atomic"
	"time"
)

func (r Resolver) authorizeSecretRead(ctx context.Context, b Binding, req *http.Request) (*executioncontrol.TargetDecision, error) {
	if req == nil || req.Method != "GET" || req.URL.RawPath != "" || req.ContentLength != 0 || len(req.TransferEncoding) != 0 || req.Header.Get("Upgrade") != "" || b.Operation || b.ScanRead || b.StructuredRead || b.RequestSetVersion != 0 {
		return nil, ErrDenied
	}
	d, e := r.Authority.Authorize(ctx, b.LeaseID, executioncontrol.TargetRequest{SecretRead: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: "GET", Path: req.URL.RequestURI()})
	if e != nil {
		return nil, e
	}
	if d.Constraints.SecretRead == nil || d.Constraints.SecretRead.ClusterID != b.ClusterID || d.Constraints.SpecDigest != b.SpecDigest || d.Constraints.ClaimGeneration != b.Generation {
		return nil, ErrDenied
	}
	return d, nil
}
func (r Resolver) serveSecretRead(w http.ResponseWriter, req *http.Request, b Binding) {
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx)
	target, e := r.Resolve(ctx, b, req)
	if e != nil {
		if errors.Is(e, store.ErrSecretConsumerNotReady) {
			http.Error(w, "consumer not ready", 425)
		} else {
			http.Error(w, "Secret authority denied", 403)
		}
		return
	}
	d, e := r.authorizeSecretRead(ctx, b, req)
	if e != nil {
		http.Error(w, "Secret authority denied", 403)
		return
	}
	t := *d.Constraints.SecretRead
	if !t.Info {
		if b.PermitID == "" || d.SecretConsumer == nil {
			http.Error(w, "missing consent binding", 403)
			return
		}
		_, e = r.Authority.Admit(ctx, b.LeaseID, executioncontrol.DispatchAdmission{TargetRequest: executioncontrol.TargetRequest{SecretRead: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: "GET", Path: t.URI()}, PermitID: b.PermitID, DispatchID: b.DispatchID, BodyDigest: b.SpecDigest})
		if e != nil {
			http.Error(w, "Secret read already admitted or denied", 409)
			return
		}
	}
	var primaryReads atomic.Int32
	config := rest.CopyConfig(target.Config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return secretSourceTransport{next: next, check: func(request *http.Request) error {
			if e := target.Validate(request.Context()); e != nil {
				return e
			}
			return target.Authorize(request)
		}, target: t, primaryReads: &primaryReads}
	})
	cs, e := kubernetes.NewForConfig(config)
	if e != nil {
		http.Error(w, "Secret source unavailable", 503)
		return
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if target.Authorize(req.Clone(ctx)) != nil {
					cancel()
					return
				}
			}
		}
	}()
	source := reader.NewClientWithClientset(cs)
	var tool tools.Tool
	if t.Info {
		tool = ktools.NewSecretInfoTool(source)
	} else {
		tool = ktools.NewSecretValueTool(source, source)
	}
	raw, _ := json.Marshal(t.Query)
	result, e := tool.Execute(ctx, raw)
	if e != nil {
		result = tools.ResultErrorWithCode(tools.ErrorToolFailed, "Secret 诊断未完成")
	}
	if !tools.Present(result).Ok {
		result = tools.ResultErrorWithCode(tools.ErrorToolFailed, "Secret 诊断未完成，请检查目标、key 与 RBAC；未提供明文")
	}
	if ctx.Err() != nil || target.Authorize(req.Clone(ctx)) != nil {
		http.Error(w, "Secret read revoked or expired", 403)
		return
	}
	delivery := secretread.Delivery{Result: &tools.ToolResult{Data: result.Data, Text: result.Text, ErrorCode: result.ErrorCode, Redacted: true, Truncated: result.Truncated}}
	observation := ""
	if !t.Info {
		delivery.Recipient = d.SecretConsumer.PublicKey
		delivery.Ciphertext, e = secretread.Seal(delivery.Recipient, b.SpecDigest, result)
		if e != nil {
			http.Error(w, "temporary delivery unavailable", 503)
			return
		}
		sealed, _ := json.Marshal(delivery)
		payload := json.RawMessage(sealed)
		requestID := store.ExecutionFieldDigest("secret-delivery\x00" + b.SpecDigest + "\x00" + delivery.Recipient)
		fact := model.PodExecObservation{Kind: "secret_delivery_observation", RequestID: requestID, ObservationID: store.GatewayObservationID(b.ExecutionID, b.Generation, requestID), ExecutionID: b.ExecutionID, Generation: b.Generation, LeaseID: b.LeaseID, SpecDigest: b.SpecDigest, CredentialVersion: d.Constraints.CredentialVersion, ObservedAt: time.Now().UTC().Truncate(time.Millisecond), ExpiresAt: d.ExpiresAt, SecretDelivery: &payload}
		if e = r.Authority.RecordObservation(ctx, fact); e != nil {
			http.Error(w, "Secret delivery audit unavailable", 503)
			return
		}
		observation = fact.ObservationID
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{"observationId": observation, "delivery": delivery})
}

type secretSourceTransport struct {
	next         http.RoundTripper
	check        func(*http.Request) error
	target       secretread.Target
	primaryReads *atomic.Int32
}

func (t secretSourceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == t.target.URI() && t.primaryReads.Add(1) > 1 {
		return nil, ErrDenied
	}
	if r.Method != "GET" {
		return nil, ErrDenied
	}
	if _, e := t.target.Check(r.URL.RequestURI()); e != nil {
		return nil, ErrDenied
	}
	if e := t.check(r); e != nil {
		return nil, e
	}
	response, e := t.next.RoundTrip(r)
	if e != nil {
		return nil, e
	}
	response.Body = &secretBoundedBody{ReadCloser: response.Body, left: 1 << 20}
	return response, nil
}

type secretBoundedBody struct {
	io.ReadCloser
	left int
}

func (b *secretBoundedBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, errors.New("Secret response budget exceeded")
	}
	if len(p) > b.left {
		p = p[:b.left]
	}
	n, e := b.ReadCloser.Read(p)
	b.left -= n
	return n, e
}
