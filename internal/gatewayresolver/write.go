package gatewayresolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	appsv1 "k8s.io/api/apps/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
)

// Fresh HTTP/1 connections prevent automatic replay on reused connections or
// HTTP/2 streams. Standard client-go auth/TLS wrappers remain unchanged.
func freshTransport(rt http.RoundTripper) (*http.Transport, error) {
	if rt == nil {
		rt = http.DefaultTransport
	}
	for i := 0; i < 8; i++ {
		wrapper, ok := rt.(utilnet.RoundTripperWrapper)
		if !ok {
			break
		}
		rt = wrapper.WrappedRoundTripper()
	}
	base, ok := rt.(*http.Transport)
	if !ok {
		return nil, ErrUnavailable
	}
	t := base.Clone()
	t.DisableKeepAlives = true
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if t.TLSClientConfig != nil {
		t.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	return t, nil
}

type failedTransport struct{}

func (failedTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, ErrUnavailable }

func (r Resolver) prepareUpdate(ctx context.Context, b Binding, request *http.Request, decision *executioncontrol.TargetDecision, config *rest.Config) ([]byte, error) {
	c := decision.Constraints
	if request.Method != "PUT" || request.Header.Get("Content-Type") != "application/json" || c.Group != "apps" || c.Resource != "deployments" || c.Replicas == nil || c.UID == "" || c.ResourceVersion == "" || b.PermitID == "" || b.DispatchID == "" || request.Body == nil {
		return nil, ErrDenied
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, 1048577))
	request.Body.Close()
	if err != nil || len(raw) > 1048576 {
		return nil, ErrDenied
	}
	var proposed appsv1.Deployment
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&proposed) != nil || d.Decode(new(any)) != io.EOF {
		return nil, ErrDenied
	}
	get := request.Clone(ctx)
	get.Method = "GET"
	get.Body = http.NoBody
	get.ContentLength = 0
	get.TransferEncoding = nil
	if _, err := r.authorize(ctx, b, get); err != nil {
		return nil, err
	}
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, ErrUnavailable
	}
	client.Timeout = 2 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	endpoint, err := url.Parse(config.Host)
	if err != nil {
		return nil, ErrUnavailable
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + request.URL.Path
	upstream, err := http.NewRequestWithContext(ctx, "GET", endpoint.String(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	upstream.Header.Set("Accept", "application/json")
	response, err := client.Do(upstream)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, ErrDenied
	}
	baseline, err := io.ReadAll(io.LimitReader(response.Body, 1048577))
	if err != nil || len(baseline) > 1048576 {
		return nil, ErrUnavailable
	}
	var current appsv1.Deployment
	if json.Unmarshal(baseline, &current) != nil || string(current.UID) != c.UID || current.ResourceVersion != c.ResourceVersion || current.Name != c.Name || current.Namespace != c.Namespace {
		return nil, ErrDenied
	}
	expected := current.DeepCopy()
	expected.Spec.Replicas = c.Replicas
	if !reflect.DeepEqual(expected, &proposed) {
		return nil, ErrDenied
	}
	// Preserve upstream fields unknown to this client version; reconstruct only
	// the approved change rather than forwarding caller-supplied JSON.
	var object map[string]any
	d = json.NewDecoder(bytes.NewReader(baseline))
	d.UseNumber()
	if d.Decode(&object) != nil {
		return nil, ErrUnavailable
	}
	spec, ok := object["spec"].(map[string]any)
	if !ok {
		return nil, ErrDenied
	}
	spec["replicas"] = json.Number(strconv.FormatInt(int64(*c.Replicas), 10))
	metadata, ok := object["metadata"].(map[string]any)
	if !ok {
		return nil, ErrDenied
	}
	annotations, _ := metadata["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		metadata["annotations"] = annotations
	}
	annotations["aegisops.io/execution-id"] = b.ExecutionID
	annotations["aegisops.io/dispatch-id"] = b.DispatchID
	annotations["aegisops.io/spec-digest"] = b.SpecDigest
	return json.Marshal(object)
}

func bodyDigest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
