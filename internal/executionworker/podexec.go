package executionworker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"
	streamapi "k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

const KubectlToolName = "kubectl"

type podExecTarget struct {
	ClusterID         string `json:"clusterId"`
	Namespace         string `json:"namespace"`
	Kind              string `json:"kind"`
	Group             string `json:"group"`
	Resource          string `json:"resource"`
	Name              string `json:"name"`
	UID               string `json:"uid"`
	Container         string `json:"container"`
	ContainerID       string `json:"containerId"`
	PodUID            string `json:"podUid"`
	ArgvDigest        string `json:"argvDigest"`
	ObservationID     string `json:"observationId,omitempty"`
	IsolationSnapshot string `json:"isolationSnapshot,omitempty"`
	ExecVerb          string `json:"execVerb,omitempty"`
}

// podExecSpec reuses the existing tool decoder for the frozen arguments. The
// digest is recomputed from the normalized argv instead of trusted as input.
func podExecSpec(spec store.ExecutionSpec) (podExecTarget, error) {
	var target podExecTarget
	if spec.ExecutorType != "cluster_tool" || (spec.ToolVersion != "1" && spec.ToolVersion != "2") || spec.ToolName != KubectlToolName {
		return target, errUnsupportedClusterSpec
	}
	if !decodeObject(spec.Target, &target) {
		return target, errUnsupportedClusterSpec
	}
	var args struct {
		Command string `json:"command"`
	}
	if !decodeObject(spec.Arguments, &args) {
		return target, errUnsupportedClusterSpec
	}
	request, matched, err := cmdplan.ParseKubectlExec(args.Command)
	if !matched || err != nil {
		return target, errUnsupportedClusterSpec
	}
	if target.ClusterID == "" || target.Namespace == "" || target.Name == "" || target.Kind != "Pod" || target.Group != "" || target.Resource != "pods" || target.UID == "" || target.PodUID != target.UID || target.Container == "" || target.ContainerID == "" || target.ArgvDigest == "" {
		return target, errUnsupportedClusterSpec
	}
	if request.Namespace != target.Namespace || request.Pod != target.Name || request.Container != "" && request.Container != target.Container {
		return target, errUnsupportedClusterSpec
	}
	if cmdplan.ArgvDigest(request.Argv) != target.ArgvDigest {
		return target, errUnsupportedClusterSpec
	}
	if spec.ToolVersion == "2" && (target.ObservationID == "" || target.IsolationSnapshot == "" || target.ExecVerb != "create") {
		return target, errUnsupportedClusterSpec
	}
	if spec.ToolVersion == "1" && (target.ObservationID != "" || target.IsolationSnapshot != "" || target.ExecVerb != "") {
		return target, errUnsupportedClusterSpec
	}
	return target, nil
}

func (dispatcher ClusterDispatcher) dispatchKubectlExec(ctx context.Context, request DispatchRequest) (Outcome, error) {
	spec, permit := request.Claim.ExecutionSpec, request.Permit
	target, err := podExecSpec(spec)
	if err != nil {
		return Outcome{}, err
	}
	if dispatcher.Gateway == nil || permit.PermitID == "" {
		return Outcome{}, errors.New("exec gateway unavailable")
	}
	config, err := dispatcher.Gateway(ctx)
	if err != nil || config == nil || config.TLSClientConfig.Insecure {
		return Outcome{}, errors.New("exec gateway unavailable")
	}
	endpoint, err := url.Parse(config.Host)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "" && endpoint.Path != "/" {
		return Outcome{}, errors.New("invalid exec gateway origin")
	}
	var args struct {
		Command string `json:"command"`
	}
	if !decodeObject(spec.Arguments, &args) {
		return Outcome{}, errUnsupportedClusterSpec
	}
	command, matched, err := cmdplan.ParseKubectlExec(args.Command)
	if !matched || err != nil {
		return Outcome{}, errUnsupportedClusterSpec
	}
	endpoint.Path = "/gateway/v1/clusters/" + target.ClusterID + "/api/v1/namespaces/" + target.Namespace + "/pods/" + target.Name + "/exec"
	query := url.Values{"container": {target.Container}, "command": command.Argv, "stdin": {"false"}, "tty": {"false"}, "stdout": {"true"}, "stderr": {"true"}}
	endpoint.RawQuery = query.Encode()
	config = rest.CopyConfig(config)
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return execDispatchTransport{next: next, permit: permit}
	})
	transport, upgrader, err := spdy.RoundTripperFor(config)
	if err != nil {
		return Outcome{}, err
	}
	status := &execStatusUpgrader{Upgrader: upgrader}
	stream, err := remotecommand.NewSPDYExecutorRejectRedirects(transport, status, http.MethodPost, endpoint)
	if err != nil {
		return Outcome{}, err
	}
	code := 0
	streamCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	const maxStreamBytes = 32 * 1024
	stdout := execOutputBuffer{remaining: maxStreamBytes}
	stderr := execOutputBuffer{remaining: maxStreamBytes}
	err = stream.StreamWithContext(streamCtx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		var exit utilexec.ExitError
		if !errors.As(err, &exit) {
			return Outcome{}, errors.New("kubectl exec outcome unknown")
		}
		code = exit.ExitStatus()
	} else if !status.received.Load() || streamCtx.Err() != nil {
		return Outcome{}, errors.New("kubectl exec outcome unknown")
	}
	return Outcome{Confirmed: true, ExitCode: &code, Goal: NotVerified, Stdout: stdout.buffer.String(), Stderr: stderr.buffer.String(), OutputTruncated: stdout.truncated || stderr.truncated}, nil
}

// client-go treats EOF on an empty status stream as success. Require an
// explicit status message on protocols that carry a structured exit status.
type execStatusUpgrader struct {
	spdy.Upgrader
	received atomic.Bool
}

func (u *execStatusUpgrader) NewConnection(resp *http.Response) (httpstream.Connection, error) {
	switch resp.Header.Get(httpstream.HeaderProtocolVersion) {
	case streamapi.StreamProtocolV4Name, streamapi.StreamProtocolV5Name:
	default:
		return nil, errors.New("exec gateway did not negotiate an exit status protocol")
	}
	conn, err := u.Upgrader.NewConnection(resp)
	if err != nil {
		return nil, err
	}
	return execStatusConnection{Connection: conn, received: &u.received}, nil
}

type execStatusConnection struct {
	httpstream.Connection
	received *atomic.Bool
}

func (c execStatusConnection) CreateStream(headers http.Header) (httpstream.Stream, error) {
	stream, err := c.Connection.CreateStream(headers)
	if err != nil || headers.Get("streamType") != "error" {
		return stream, err
	}
	return execStatusStream{Stream: stream, received: c.received}, nil
}

type execStatusStream struct {
	httpstream.Stream
	received *atomic.Bool
}

func (s execStatusStream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if n > 0 {
		s.received.Store(true)
	}
	return n, err
}

type execDispatchTransport struct {
	next   http.RoundTripper
	permit store.ExecutionPermit
}

func (transport execDispatchTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	permit := transport.permit
	request.Header.Set("X-AegisOps-Lease-ID", permit.TargetLeaseRef)
	request.Header.Set("X-AegisOps-Execution-ID", permit.ExecutionID)
	request.Header.Set("X-AegisOps-Spec-Digest", permit.SpecDigest)
	request.Header.Set("X-AegisOps-Claim-Generation", strconv.FormatInt(permit.ClaimGeneration, 10))
	request.Header.Set("X-AegisOps-Permit-ID", permit.PermitID)
	request.Header.Set("X-AegisOps-Dispatch-ID", permit.DispatchID)
	return transport.next.RoundTrip(request)
}

type execOutputBuffer struct {
	buffer    bytes.Buffer
	remaining int
	truncated bool
}

func (out *execOutputBuffer) Write(data []byte) (int, error) {
	limit := min(out.remaining, len(data))
	out.buffer.Write(data[:limit])
	out.remaining -= limit
	out.truncated = out.truncated || limit < len(data)
	return len(data), nil
}
