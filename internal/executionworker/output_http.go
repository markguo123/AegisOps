package executionworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/store"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
)

// HTTPOutputUploader uses the Worker's authenticated internal API client.
// It returns only the opaque reference to put in ExecutionResult.OutputRef.
func HTTPOutputUploader(client *http.Client, origin string) func(context.Context, store.ExecutionFence, string) (string, error) {
	return func(ctx context.Context, fence store.ExecutionFence, content string) (string, error) {
		base, err := url.Parse(origin)
		if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil ||
			base.RawQuery != "" || base.Fragment != "" || base.Path != "" && base.Path != "/" ||
			client == nil || !workloadidentity.Identifier(fence.ExecutionID) || fence.Generation <= 0 {
			return "", errors.New("invalid output upload endpoint or claim")
		}
		base.Path = "/internal/v1/executions/" + fence.ExecutionID + "/output"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.String(), strings.NewReader(content))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set("X-Request-ID", rand.Text())
		req.Header.Set("X-Claim-Generation", strconv.FormatInt(fence.Generation, 10))
		transport := *client
		transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := transport.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			return "", errors.New("output upload rejected")
		}
		var envelope struct {
			Data struct {
				OutputRef string `json:"outputRef"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil || !workloadidentity.Identifier(envelope.Data.OutputRef) {
			return "", errors.New("bad output upload receipt")
		}
		return envelope.Data.OutputRef, nil
	}
}
