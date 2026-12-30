package gatewayresolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/executioncontrol"
	"github.com/k8s-ai/k8s-ai/internal/k8sgateway"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"github.com/k8s-ai/k8s-ai/internal/settings"
	"github.com/k8s-ai/k8s-ai/internal/workloadidentity"
	"k8s.io/apimachinery/pkg/util/sets"
	krequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type Credentials interface {
	ExecutionConfig(context.Context, string) ([]byte, string, error)
	ExecutionVersion(context.Context, string) (string, error)
}

// Binding carries references supplied by the authenticated execution channel.
// Its target and permissions are resolved by API, never accepted from a tool.
type Binding struct {
	SecretRead                                  bool
	Operation                                   bool
	Ordinal                                     int
	ScanRead                                    bool
	StructuredRead                              bool
	LeaseID, ExecutionID, ClusterID, SpecDigest string
	PermitID, DispatchID                        string
	Generation                                  int64
	RequestSetVersion                           int
}

type Resolver struct {
	Cipher      settings.SecretCipher
	Authority   HTTPAuthority
	Credentials Credentials
	Identity    workloadidentity.Authenticator
}

var requestInfo = krequest.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

func (r Resolver) authorize(ctx context.Context, b Binding, request *http.Request) (*executioncontrol.TargetDecision, error) {
	if b.SecretRead {
		return r.authorizeSecretRead(ctx, b, request)
	}
	if b.Operation {
		return r.authorizeOperation(ctx, b, request)
	}
	if b.ScanRead {
		return r.authorizeScanRead(ctx, b, request)
	}
	if b.StructuredRead {
		return r.authorizeStructuredRead(ctx, b, request)
	}
	if b.RequestSetVersion != 0 {
		return r.authorizeRequestSet(ctx, b, request)
	}
	if request == nil || request.URL == nil || request.Method != http.MethodGet && request.Method != http.MethodPut || request.URL.IsAbs() || request.URL.RawPath != "" || request.Header.Get("Upgrade") != "" || strings.Contains(request.URL.Path, "//") || strings.Contains(request.URL.Path, "..") || request.Method == "GET" && (request.ContentLength != 0 || len(request.TransferEncoding) != 0) {
		return nil, ErrDenied
	}
	// HTTP/2 represents an empty GET with a non-nil request body. Require an
	// explicitly empty framing and normalize it rather than relying on pointer
	// equality with http.NoBody. No request payload is forwarded.
	if request.Method == "GET" && request.Body != nil {
		_ = request.Body.Close()
		request.Body = http.NoBody
	}
	info, err := requestInfo.NewRequestInfo(request)
	if err != nil || !info.IsResourceRequest || info.Subresource != "" || info.APIVersion != "v1" {
		return nil, ErrDenied
	}
	var involvedUID string
	namespace := info.Namespace
	switch info.Verb {
	case "get", "update":
		if info.Name == "" || request.URL.RawQuery != "" {
			return nil, ErrDenied
		}
	case "list":
		if request.Method != http.MethodGet || info.APIGroup != "" ||
			info.Name != "" {
			return nil, ErrDenied
		}
		switch info.Resource {
		case "pods":
			if info.Namespace == "" && request.URL.Path == "/api/v1/pods" {
				namespace = "*"
			} else if info.Namespace == "" || request.URL.Path != "/api/v1/namespaces/"+info.Namespace+"/pods" {
				return nil, ErrDenied
			}
			if request.URL.RawQuery != "limit=100" {
				return nil, ErrDenied
			}
		case "events":
			if info.Namespace == "" || request.URL.Path != "/api/v1/namespaces/"+info.Namespace+"/events" {
				return nil, ErrDenied
			}
			if request.URL.RawQuery == "limit=100" {
				break
			}
			query, err := url.ParseQuery(request.URL.RawQuery)
			const prefix = "involvedObject.uid="
			uid, ok := strings.CutPrefix(query.Get("fieldSelector"), prefix)
			want := url.Values{"fieldSelector": {prefix + uid}, "limit": {"100"}}
			if err != nil || !ok || !workloadidentity.Identifier(uid) || request.URL.RawQuery != want.Encode() {
				return nil, ErrDenied
			}
			involvedUID = uid
		default:
			return nil, ErrDenied
		}
	default:
		return nil, ErrDenied
	}
	input := executioncontrol.TargetRequest{ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Group: info.APIGroup, Resource: info.Resource, Subresource: info.Subresource, Namespace: namespace, Name: info.Name, Verb: info.Verb, InvolvedUID: involvedUID}
	decision, err := r.Authority.Authorize(ctx, b.LeaseID, input)
	if err != nil {
		return nil, err
	}
	c := decision.Constraints
	if c.ObserveExec != (request.Header.Get("X-AegisOps-Observe-Exec") == "1") {
		return nil, ErrDenied
	}
	if c.ClaimGeneration != b.Generation || c.SpecDigest != b.SpecDigest || c.CredentialVersion == "" || c.ActorID == "" || c.WorkerID == "" || c.Group != info.APIGroup || c.Resource != info.Resource || c.Namespace != namespace || c.Name != info.Name || c.InvolvedUID != involvedUID || !slices.Contains(c.Verbs, info.Verb) {
		return nil, ErrDenied
	}
	return decision, nil
}

// authorizeRequestSet 处理受控只读请求集（v3）：Gateway 只解析实际 HTTP 请求
// 事实，由 API 按冻结规则复核。任何解析失败或规则不命中都拒绝。
func (r Resolver) authorizeRequestSet(ctx context.Context, b Binding, request *http.Request) (*executioncontrol.TargetDecision, error) {
	if request == nil || request.URL == nil || request.Method != http.MethodGet || request.URL.IsAbs() ||
		request.URL.RawPath != "" || request.Header.Get("Upgrade") != "" ||
		request.ContentLength != 0 || len(request.TransferEncoding) != 0 {
		return nil, ErrDenied
	}
	if request.Body != nil {
		_ = request.Body.Close()
		request.Body = http.NoBody
	}
	facts, err := requestset.Facts(request.Method, request.URL.RequestURI())
	if err != nil || facts.Subresource == "log" || facts.Group == "" && facts.Resource == "configmaps" {
		return nil, ErrDenied
	}
	input := executioncontrol.TargetRequest{
		ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID,
		RequestSetVersion: b.RequestSetVersion, Method: "GET", Path: facts.Path,
		Group: facts.Group, Version: facts.Version, Resource: facts.Resource, Subresource: facts.Subresource,
		Namespace: facts.Namespace, Name: facts.Name, Verb: facts.Verb,
		LabelSelector: facts.LabelSelector, FieldSelector: facts.FieldSelector, Limit: facts.Limit,
		Continue: facts.Continue, ParentFacts: facts.ParentFacts,
	}
	decision, err := r.Authority.Authorize(ctx, b.LeaseID, input)
	if err != nil {
		return nil, err
	}
	c := decision.Constraints
	if c.RequestSetVersion != requestset.Version || c.RequestSetVersion != b.RequestSetVersion ||
		c.ClaimGeneration != b.Generation || c.SpecDigest != b.SpecDigest || c.CredentialVersion == "" ||
		c.ActorID == "" || c.WorkerID == "" || len(c.Requests) == 0 {
		return nil, ErrDenied
	}
	set := requestset.Set{RequestSetVersion: c.RequestSetVersion, Requests: c.Requests}
	if err := set.Validate(); err != nil || set.Find(facts) == nil {
		return nil, ErrDenied
	}
	return decision, nil
}

// Resolve first checks API authority, then reads the embedded target credential.
// Every proxied request rechecks authority synchronously; no allow cache or
// business database is used here. Writes require single-use dispatch admission.
func (r Resolver) Resolve(ctx context.Context, b Binding, initial *http.Request) (k8sgateway.BoundTarget, error) {
	if r.Credentials == nil || !workloadidentity.Identifier(b.LeaseID) || !workloadidentity.Identifier(b.ExecutionID) || !workloadidentity.Identifier(b.ClusterID) || b.Generation <= 0 || b.SpecDigest == "" {
		return k8sgateway.BoundTarget{}, ErrDenied
	}
	if initial == nil || initial.Method != "GET" && !b.Operation || r.Identity.Audience != "gateway" || (b.PermitID != "" || b.DispatchID != "") && (!workloadidentity.Identifier(b.PermitID) || !workloadidentity.Identifier(b.DispatchID)) {
		return k8sgateway.BoundTarget{}, ErrDenied
	}
	identity, err := r.Identity.Authenticate(ctx, initial.TLS)
	if err != nil {
		return k8sgateway.BoundTarget{}, identityFailure(err)
	}
	if identity.Role != "tool-executor" {
		return k8sgateway.BoundTarget{}, ErrDenied
	}
	// The worker has an audience-specific certificate for Gateway. Bind it to
	// the same role/instance's API principal used by the execution claim fence.
	holder := holderFor(identity)
	decision, err := r.authorize(ctx, b, initial)
	if err != nil {
		return k8sgateway.BoundTarget{}, err
	}
	if decision.Constraints.WorkerID != holder {
		return k8sgateway.BoundTarget{}, ErrDenied
	}
	data, version, err := r.Credentials.ExecutionConfig(ctx, b.ClusterID)
	if err != nil {
		return k8sgateway.BoundTarget{}, ErrUnavailable
	}
	defer clear(data)
	if version != decision.Constraints.CredentialVersion {
		return k8sgateway.BoundTarget{}, ErrDenied
	}
	config, err := readTargetConfig(data)
	if err != nil {
		return k8sgateway.BoundTarget{}, err
	}
	if b.PermitID != "" {
		config.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			t, err := freshTransport(rt)
			if err != nil {
				return failedTransport{}
			}
			return t
		}
	}
	until := decision.ExpiresAt
	validate := func(ctx context.Context) error {
		if _, err := r.Identity.Authenticate(ctx, initial.TLS); err != nil {
			return identityFailure(err)
		}
		if !time.Now().Before(until) {
			return ErrDenied
		}
		current, err := r.Credentials.ExecutionVersion(ctx, b.ClusterID)
		if err != nil {
			return ErrUnavailable
		}
		if current != version {
			return ErrDenied
		}
		return nil
	}
	var revalidate func(*http.Request) error
	var creationBody []byte
	rewrite := operationRewrite(decision)
	if decision.Constraints.Operation != nil && decision.Constraints.Operation.Create != nil {
		baseRewrite := rewrite
		rewrite = func(request *http.Request) error {
			if baseRewrite != nil {
				if err := baseRewrite(request); err != nil {
					return err
				}
			}
			if len(creationBody) > 0 {
				request.Body = io.NopCloser(bytes.NewReader(creationBody))
				request.ContentLength = int64(len(creationBody))
				request.GetBody = nil
			}
			return nil
		}
	}
	if b.Operation {
		revalidate = func(request *http.Request) error {
			if err := validate(request.Context()); err != nil {
				return err
			}
			return r.revalidateOperation(request.Context(), b, request, decision)
		}
	}
	return k8sgateway.BoundTarget{Release: func() { clear(creationBody) }, ConstrainedCreate: decision.Constraints.Operation != nil && decision.Constraints.Operation.Create != nil, Operation: b.Operation, RewriteRequest: rewrite, Revalidate: revalidate, SecretMetadataOnly: b.ScanRead, ModifyResponse: r.operationResponse(b, decision, r.structuredResponse(b, decision)), ConstrainedUpdate: b.PermitID != "" && decision.Constraints.Replicas != nil, Config: config, Validate: validate, Authorize: func(request *http.Request) error {
		if err := validate(request.Context()); err != nil {
			return err
		}
		current, err := r.authorize(request.Context(), b, request)
		if err != nil {
			return err
		}
		if b.ScanRead {
			if err := validateScanLog(request.Context(), config, *current.Constraints.ScanRead, request); err != nil {
				return err
			}
		}
		if current.Constraints.CredentialVersion != version {
			return ErrDenied
		}
		if current.Constraints.WorkerID != holder {
			return ErrDenied
		}
		if current.Constraints.StructuredRead != nil && current.Constraints.StructuredRead.Tool == "get_logs" {
			if err := validateLogPod(request.Context(), config, *current.Constraints.StructuredRead); err != nil {
				return err
			}
		}
		if b.Operation && current.Constraints.Operation.Create != nil {
			var err error
			creationBody, err = r.prepareCreatePayload(*current.Constraints.Operation, request, current.CreateInputs, b.ExecutionID)
			if err != nil {
				return err
			}
		}
		if b.Operation && !current.Constraints.Operation.Prepare && request.Method != "GET" {
			input, err := operationAdmission(b, request)
			if err != nil {
				return err
			}
			if _, err := r.Authority.Admit(request.Context(), b.LeaseID, input); err != nil {
				return err
			}
		}
		if request.Method == "PUT" && !b.Operation {
			body, err := r.prepareUpdate(request.Context(), b, request, current, config)
			if err != nil {
				return err
			}
			if err := validate(request.Context()); err != nil {
				return err
			}
			c := current.Constraints
			input := executioncontrol.DispatchAdmission{TargetRequest: executioncontrol.TargetRequest{ExecutionID: b.ExecutionID, Generation: b.Generation, SpecDigest: b.SpecDigest, ClusterID: b.ClusterID, Group: c.Group, Resource: c.Resource, Namespace: c.Namespace, Name: c.Name, Verb: "update"}, PermitID: b.PermitID, DispatchID: b.DispatchID, BodyDigest: bodyDigest(body)}
			if _, err := r.Authority.Admit(request.Context(), b.LeaseID, input); err != nil {
				return err
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
			request.ContentLength = int64(len(body))
			request.GetBody = nil
			request.TransferEncoding = nil
		}
		return validate(request.Context())
	}}, nil
}

func identityFailure(err error) error {
	if errors.Is(err, workloadidentity.ErrUnauthenticated) || errors.Is(err, workloadidentity.ErrWrongAudience) {
		return ErrDenied
	}
	return ErrUnavailable
}

// holderFor binds a Gateway-side caller identity to the same role/instance's
// API principal used by the execution claim fence.
func holderFor(identity workloadidentity.Identity) string {
	principal, _ := url.Parse(identity.Principal)
	principal.Path = "/api/" + identity.Role + "/" + identity.Instance
	digest := sha256.Sum256([]byte(principal.String()))
	return "controlapi:" + hex.EncodeToString(digest[:])
}

// readTargetConfig accepts only the portable embedded-credential adapter. It
// never enables plugin execution or file credential refresh through this path.
func readTargetConfig(data []byte) (*rest.Config, error) {
	config, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		return nil, ErrUnavailable
	}
	if config.ExecProvider != nil || config.AuthProvider != nil || config.BearerTokenFile != "" || config.TLSClientConfig.CAFile != "" || config.TLSClientConfig.CertFile != "" || config.TLSClientConfig.KeyFile != "" {
		return nil, ErrDenied
	}
	return config, nil
}

// Open reuses the existing credential-stripping, loopback Gateway transport.
// It returns only the restricted channel, never target credential material.
func (r Resolver) Open(ctx context.Context, b Binding, initial *http.Request) (k8sgateway.Lease, error) {
	target, err := r.Resolve(ctx, b, initial)
	if err != nil {
		return k8sgateway.Lease{}, err
	}
	gateway := k8sgateway.NewInProcess(func(_ context.Context, targetID string) (k8sgateway.BoundTarget, error) {
		if targetID != b.ClusterID {
			return k8sgateway.BoundTarget{}, ErrDenied
		}
		return target, nil
	})
	return gateway.Open(ctx, k8sgateway.OpenRequest{TargetID: b.ClusterID, ExecutionID: b.ExecutionID, ReadOnly: b.PermitID == ""})
}
