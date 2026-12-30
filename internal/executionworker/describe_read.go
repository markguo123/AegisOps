package executionworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/client-go/rest"
)

// Native describe may issue unbounded ancillary reads. The explicit fallback
// permitted by contract 07 returns only the exact primary's safe projection.
func dispatchBoundedDescribe(ctx context.Context, config *rest.Config, read kubectlReadSpec) (Outcome, error) {
	var rule *requestset.Rule
	for i := range read.set.Requests {
		if read.set.Requests[i].Purpose == requestset.PurposePrimary {
			if rule != nil {
				return Outcome{}, errUnsupportedClusterSpec
			}
			rule = &read.set.Requests[i]
		}
	}
	if rule == nil || rule.Name == "" {
		return Outcome{}, errUnsupportedClusterSpec
	}
	base, err := url.Parse(config.Host)
	if err != nil {
		return Outcome{}, err
	}
	path := "/api/" + rule.Version
	if rule.Group != "" {
		path = "/apis/" + rule.Group + "/" + rule.Version
	}
	if rule.Namespace != "" {
		path += "/namespaces/" + rule.Namespace
	}
	base.Path += path + "/" + rule.Resource + "/" + rule.Name
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return Outcome{}, err
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request, err := http.NewRequestWithContext(ctx, "GET", base.String(), nil)
	if err != nil {
		return Outcome{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return Outcome{}, err
	}
	defer response.Body.Close()
	const max = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, max+1))
	if err != nil || len(raw) > max {
		return Outcome{}, errors.New("describe primary exceeds response budget")
	}
	code := 0
	var object map[string]any
	if response.StatusCode < 200 || response.StatusCode >= 300 || json.Unmarshal(raw, &object) != nil {
		code = 1
		return Outcome{Confirmed: true, Goal: GoalNotMet, ExitCode: &code, Stderr: "describe 主对象读取失败，未执行附属请求。"}, nil
	}
	metadata, _ := object["metadata"].(map[string]any)
	identity := map[string]any{}
	for _, key := range []string{"name", "namespace", "uid", "resourceVersion", "generation"} {
		if value, ok := metadata[key]; ok {
			identity[key] = value
		}
	}
	status, _ := object["status"].(map[string]any)
	safeStatus := map[string]any{}
	for _, key := range []string{"phase", "conditions", "replicas", "readyReplicas", "availableReplicas", "observedGeneration", "numberReady", "desiredNumberScheduled"} {
		if value, ok := status[key]; ok {
			safeStatus[key] = value
		}
	}
	note := "describe 未查全：仅返回已授权主对象的安全状态摘要，未执行原生 describe 的隐式关联请求。"
	summary, _ := json.Marshal(map[string]any{"kind": object["kind"], "metadata": identity, "status": safeStatus, "partial": true, "note": note})
	return Outcome{Confirmed: true, Goal: GoalMet, ExitCode: &code, Stdout: store.RedactJSONPayload(string(summary)), OutputNote: note}, nil
}
