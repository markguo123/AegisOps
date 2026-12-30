package gatewayresolver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/executionworker"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func (r Resolver) structuredResponse(binding Binding, decision *executioncontrol.TargetDecision) func(*http.Response) error {
	if binding.ScanRead {
		return safeScanResponse
	}
	if !binding.StructuredRead || decision.Constraints.StructuredRead == nil {
		return nil
	}
	target := *decision.Constraints.StructuredRead
	if target.Tool != "list_resources" && target.Tool != executionworker.PodLogObserveTool {
		return nil
	}
	return func(response *http.Response) error {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil
		}
		const max = 1 << 20
		raw, err := io.ReadAll(io.LimitReader(response.Body, max+1))
		response.Body.Close()
		if err != nil || len(raw) > max {
			return ErrDenied
		}
		var object struct {
			Kind     string `json:"kind"`
			Metadata struct {
				UID       string `json:"uid"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
				Continue  string `json:"continue"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Name string `json:"name"`
				} `json:"containers"`
				InitContainers []struct {
					Name string `json:"name"`
				} `json:"initContainers"`
			} `json:"spec"`
		}
		if json.Unmarshal(raw, &object) != nil {
			return ErrDenied
		}
		requestID := store.ExecutionFieldDigest("structured-read\x00" + binding.SpecDigest)
		fact := model.PodExecObservation{Kind: "resource_read_observation", RequestID: requestID, ObservationID: store.GatewayObservationID(binding.ExecutionID, binding.Generation, requestID), ExecutionID: binding.ExecutionID, Generation: binding.Generation, LeaseID: binding.LeaseID, SpecDigest: binding.SpecDigest, CredentialVersion: decision.Constraints.CredentialVersion, ObservedAt: time.Now().UTC().Truncate(time.Millisecond), ExpiresAt: decision.ExpiresAt}
		if target.Tool == "list_resources" {
			if object.Kind != target.Query.Kind+"List" {
				return ErrDenied
			}
			if len(object.Metadata.Continue) > 8192 {
				return ErrDenied
			}
			if object.Metadata.Continue != "" {
				fact.NextPageTokenDigest = store.ExecutionFieldDigest(object.Metadata.Continue)
			}
		} else {
			if object.Kind != "Pod" || object.Metadata.Name != target.Query.Name || object.Metadata.Namespace != target.Query.Namespace || object.Metadata.UID == "" {
				return ErrDenied
			}
			fact.PodUID = object.Metadata.UID
			for _, c := range object.Spec.Containers {
				fact.ContainerNames = append(fact.ContainerNames, c.Name)
			}
			for _, c := range object.Spec.InitContainers {
				fact.InitContainerNames = append(fact.InitContainerNames, c.Name)
			}
		}
		if err := r.Authority.RecordObservation(response.Request.Context(), fact); err != nil {
			return err
		}
		response.Body = io.NopCloser(bytes.NewReader(raw))
		response.ContentLength = int64(len(raw))
		response.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return nil
	}
}

func (r Resolver) authorizeStructuredRead(ctx context.Context, b Binding, request *http.Request) (*executioncontrol.TargetDecision, error) {
	if b.RequestSetVersion != 0 || request == nil || request.URL == nil || request.Method != "GET" || request.URL.IsAbs() || request.URL.RawPath != "" || request.URL.ForceQuery || request.Header.Get("Upgrade") != "" || request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
		return nil, ErrDenied
	}
	if request.Body != nil {
		request.Body.Close()
		request.Body = http.NoBody
	}
	decision, err := r.Authority.Authorize(ctx, b.LeaseID, executioncontrol.TargetRequest{StructuredRead: true, ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Method: "GET", Path: request.URL.RequestURI()})
	if err != nil {
		return nil, err
	}
	c := decision.Constraints
	if c.StructuredRead == nil || c.StructuredRead.ClusterID != b.ClusterID || c.StructuredRead.Query.URI(c.StructuredRead.Tool) != request.URL.RequestURI() || c.SpecDigest != b.SpecDigest || c.ClaimGeneration != b.Generation || c.CredentialVersion == "" || c.ActorID == "" || c.WorkerID == "" {
		return nil, ErrDenied
	}
	return decision, nil
}

func validateLogPod(ctx context.Context, config *rest.Config, target executionworker.ResourceReadTarget) error {
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return ErrUnavailable
	}
	q := target.Query
	pod, err := client.CoreV1().Pods(q.Namespace).Get(ctx, q.Name, metav1.GetOptions{})
	if err != nil || pod == nil || string(pod.UID) != q.UID {
		return ErrDenied
	}
	if q.Container == "" {
		if len(pod.Spec.Containers) != 1 {
			return ErrDenied
		}
		return nil
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == q.Container {
			return nil
		}
	}
	for _, container := range pod.Spec.InitContainers {
		if container.Name == q.Container {
			return nil
		}
	}
	return ErrDenied
}

// Bounded logs are still cancellable streams. Recheck current authority while
// upstream is producing bytes, so revocation does not wait for EOF.
func (r Resolver) serveStructuredResource(w http.ResponseWriter, request *http.Request, target k8sgateway.BoundTarget) {
	if target.Release != nil {
		defer target.Release()
	}
	ctx, cancel := context.WithTimeout(request.Context(), 30*time.Second)
	defer cancel()
	request = request.WithContext(ctx)
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				reviewCtx, release := context.WithTimeout(ctx, 1500*time.Millisecond)
				check := target.Authorize
				if target.Revalidate != nil {
					check = target.Revalidate
				}
				err := check(request.Clone(reviewCtx))
				release()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	k8sgateway.ServeBoundResource(w, request, target)
}
