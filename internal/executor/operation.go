package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/model"
	"k8s.io/client-go/rest"
)

// ExecuteOperationRequests dispatches the exact approved HTTP requests once, in order.
func ExecuteOperationRequests(ctx context.Context, config *rest.Config, requests []model.OperationRequest) (Result, error) {
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return Result{}, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	result := Result{SubmissionStatus: "not_submitted"}
	for ordinal, planned := range requests {
		request, err := http.NewRequestWithContext(ctx, planned.Method, strings.TrimRight(config.Host, "/")+planned.URI, bytes.NewBufferString(planned.Body))
		if err != nil {
			return result, err
		}
		request.GetBody = nil
		request.Header.Set("Content-Type", planned.ContentType)
		request.Header.Set("X-AegisOps-Operation-Ordinal", strconv.Itoa(ordinal))
		response, err := client.Do(request)
		if err != nil {
			result.SubmissionStatus = "unknown"
			return result, &SubmissionUnknownError{cause: err}
		}
		data, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
		response.Body.Close()
		if readErr != nil {
			result.SubmissionStatus = "unknown"
			return result, &SubmissionUnknownError{cause: readErr}
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			result.ExitCode = 1
			result.Stderr = fmt.Sprintf("第 %d 个请求返回 HTTP %d", ordinal+1, response.StatusCode)
			result.SubmissionStatus = "failed"
			if response.StatusCode >= 500 {
				result.SubmissionStatus = "unknown"
				return result, &SubmissionUnknownError{cause: fmt.Errorf("HTTP %d after dispatch", response.StatusCode)}
			}
			return result, nil
		}
		if len(data) > 65536 {
			result.Truncated = true
		}
		if planned.Method == "POST" {
			var object struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Metadata   struct {
					Name            string `json:"name"`
					Namespace       string `json:"namespace"`
					UID             string `json:"uid"`
					ResourceVersion string `json:"resourceVersion"`
					Generation      int64  `json:"generation"`
				} `json:"metadata"`
			}
			if json.Unmarshal(data, &object) == nil {
				result.CreatedObjects = append(result.CreatedObjects, ApplyResult{APIVersion: object.APIVersion, Kind: object.Kind, Name: object.Metadata.Name, Namespace: object.Metadata.Namespace, UID: object.Metadata.UID, ResourceVersion: object.Metadata.ResourceVersion, Generation: object.Metadata.Generation})
			}
		}
		result.SubmissionStatus = "submitted"
		result.Stdout += fmt.Sprintf("%s %s 已提交。\n", planned.Method, planned.URI)
		// Verification uses the same current authorization and exact object path.
		u := planned.URI
		if cut := strings.IndexByte(u, '?'); cut >= 0 {
			u = u[:cut]
		}
		if planned.Method == "POST" {
			var object struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			}
			if json.Unmarshal([]byte(planned.Body), &object) != nil || object.Metadata.Name == "" {
				result.SymptomStatus = "unverified"
				continue
			}
			if strings.HasSuffix(u, "/secrets") {
				result.SymptomStatus = "unverified"
				continue
			}
			u += "/" + object.Metadata.Name
		}
		verify, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(config.Host, "/")+u, nil)
		if err != nil {
			return result, err
		}
		observed, err := client.Do(verify)
		if err != nil {
			result.SymptomStatus = "unverified"
			continue
		}
		io.Copy(io.Discard, io.LimitReader(observed.Body, 65536))
		observed.Body.Close()
		result.Stdout += fmt.Sprintf("回读 HTTP %d。\n", observed.StatusCode)
		result.SymptomStatus = "unverified"
		if planned.Method == "DELETE" && observed.StatusCode != 404 || planned.Method != "DELETE" && (observed.StatusCode < 200 || observed.StatusCode >= 300) {
			result.SymptomStatus = "unverified"
		}
	}
	return result, nil
}
