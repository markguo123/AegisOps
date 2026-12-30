package gatewayresolver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/scanread"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	"k8s.io/client-go/rest"
)

func (r Resolver) authorizeScanRead(ctx context.Context, b Binding, request *http.Request) (*executioncontrol.TargetDecision, error) {
	if b.StructuredRead || b.RequestSetVersion != 0 || request == nil || request.URL == nil || request.URL.IsAbs() || request.URL.RawPath != "" || request.Method != "GET" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 || request.Header.Get("Upgrade") != "" {
		return nil, ErrDenied
	}
	if request.Body != nil {
		request.Body.Close()
		request.Body = http.NoBody
	}
	decision, err := r.Authority.Authorize(ctx, b.LeaseID, executioncontrol.TargetRequest{ScanRead: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: request.Method, Path: request.URL.RequestURI()})
	if err != nil {
		return nil, err
	}
	c := decision.Constraints
	if c.ScanRead == nil || c.ScanRead.ClusterID != b.ClusterID || c.SpecDigest != b.SpecDigest || c.ClaimGeneration != b.Generation || c.CredentialVersion == "" || c.ActorID == "" || c.WorkerID == "" {
		return nil, ErrDenied
	}
	if _, _, err := c.ScanRead.RequestTarget(request.Method, request.URL.RequestURI()); err != nil {
		return nil, ErrDenied
	}
	return decision, nil
}

func validateScanLog(ctx context.Context, config *rest.Config, target scanread.Target, request *http.Request) error {
	facts, _, err := target.RequestTarget(request.Method, request.URL.RequestURI())
	if err != nil {
		return ErrDenied
	}
	if facts.Subresource != "log" {
		return nil
	}
	uid := request.Header.Get("X-AegisOps-Scan-Pod-UID")
	if uid == "" || len(uid) > 256 {
		return ErrDenied
	}
	return validateLogPod(ctx, config, executionworker.ResourceReadTarget{ClusterID: target.ClusterID, Tool: "get_logs", Query: ktools.RemoteReadQuery{Kind: "Pod", Namespace: facts.Namespace, Name: facts.Name, UID: uid, Container: request.URL.Query().Get("container")}})
}

// Secret values are removed inside Gateway before the scanner receives metadata and key names.
func safeScanResponse(response *http.Response) error {
	if response.StatusCode < 200 || response.StatusCode >= 300 || response.Request == nil || !strings.HasSuffix(response.Request.URL.Path, "/secrets") {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (8<<20)+1))
	response.Body.Close()
	if err != nil || len(raw) > 8<<20 {
		return ErrDenied
	}
	var list struct {
		APIVersion string          `json:"apiVersion"`
		Kind       string          `json:"kind"`
		Metadata   json.RawMessage `json:"metadata"`
		Items      []struct {
			Metadata struct {
				Name            string `json:"name"`
				Namespace       string `json:"namespace"`
				UID             string `json:"uid"`
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Type      string                     `json:"type"`
			Immutable *bool                      `json:"immutable,omitempty"`
			Data      map[string]json.RawMessage `json:"data"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || list.Kind != "SecretList" {
		return ErrDenied
	}
	for i := range list.Items {
		for key := range list.Items[i].Data {
			list.Items[i].Data[key] = json.RawMessage(`""`)
		}
	}
	clean, err := json.Marshal(list)
	if err != nil {
		return ErrDenied
	}
	response.Body = io.NopCloser(bytes.NewReader(clean))
	response.ContentLength = int64(len(clean))
	response.Header.Del("Content-Length")
	return nil
}
