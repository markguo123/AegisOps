package operationplan

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/manifestx"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"k8s.io/apimachinery/pkg/util/sets"
	krequest "k8s.io/apiserver/pkg/endpoints/request"
)

const Version = "4"
const PrepareTool = "operation_prepare"
const MaxRequests = 64

type Proposal struct {
	Command string `json:"command"`
	Source  string `json:"source,omitempty"`
}

type Target struct {
	Create    *CreateSpec              `json:"create,omitempty"`
	Command   string                   `json:"command,omitempty"`
	ClusterID string                   `json:"clusterId"`
	Namespace string                   `json:"namespace,omitempty"`
	Allowed   []authz.Target           `json:"allowed"`
	Requests  []model.OperationRequest `json:"requests,omitempty"`
	Prepare   bool                     `json:"prepare,omitempty"`
	Source    string                   `json:"source,omitempty"`
}

type CreateSpec struct {
	Manifest       string           `json:"manifest"`
	Policy         manifestx.Policy `json:"policy"`
	Limits         manifestx.Limits `json:"limits"`
	SecretAccess   string           `json:"secretAccess"`
	Verify         bool             `json:"verify,omitempty"`
	TimeoutSeconds int              `json:"timeoutSeconds,omitempty"`
	ExpiresAt      int64            `json:"expiresAt"`
}
type CreateQuery struct {
	Mode           string `json:"mode"`
	Manifest       string `json:"manifest,omitempty"`
	ProposalID     string `json:"proposal_id,omitempty"`
	Verify         bool   `json:"verify,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
}

var infoFactory = krequest.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}

func Facts(cluster, method, uri string) (authz.Target, bool, error) {
	return requestFacts(cluster, method, uri, false)
}

func requestFacts(cluster, method, uri string, create bool) (authz.Target, bool, error) {
	bad := errors.New("unsupported operation request")
	u, err := url.ParseRequestURI(uri)
	if err != nil || u.IsAbs() || u.RawPath != "" || u.ForceQuery || strings.Contains(u.Path, "..") || strings.Contains(u.Path, "//") {
		return authz.Target{}, false, bad
	}
	r := &http.Request{Method: method, URL: u}
	info, err := infoFactory.NewRequestInfo(r)
	if err != nil {
		return authz.Target{}, false, bad
	}
	if !info.IsResourceRequest {
		if method == "GET" && (u.Path == "/api" || u.Path == "/apis" || u.Path == "/version" || strings.HasPrefix(u.Path, "/apis/") || strings.HasPrefix(u.Path, "/api/")) {
			return authz.Target{ClusterID: cluster, Namespace: "*", Actions: []string{authz.ActionRead}}, true, nil
		}
		return authz.Target{}, false, bad
	}
	if info.Resource == "secrets" && !create || info.Subresource != "" && info.Subresource != "scale" {
		return authz.Target{}, false, bad
	}
	action := authz.ActionRead
	switch method {
	case "GET":
	case "PATCH", "PUT":
		action = authz.ActionOperate
	case "POST":
		if !create {
			return authz.Target{}, false, bad
		}
		action = authz.ActionOperate
	case "DELETE":
		action = authz.ActionDestroy
	default:
		return authz.Target{}, false, bad
	}
	if method != "GET" && method != "POST" && info.Name == "" {
		return authz.Target{}, false, bad
	}
	clusterScoped, supported := authz.ProfileResource(info.APIGroup, info.Resource, action)
	if create && info.APIGroup == "" && info.Resource == "secrets" {
		clusterScoped, supported = false, true
	}
	if !supported {
		return authz.Target{}, false, bad
	}
	ns := info.Namespace
	if ns == "" && !clusterScoped {
		ns = "*"
	}
	query, e := url.ParseQuery(u.RawQuery)
	if e != nil {
		return authz.Target{}, false, bad
	}
	for key, values := range query {
		if len(values) != 1 {
			return authz.Target{}, false, bad
		}
		if create && key == "dryRun" && values[0] == "All" {
			continue
		}
		if !slices.Contains([]string{"fieldManager", "fieldValidation", "timeout", "resourceVersion", "limit", "continue", "labelSelector", "fieldSelector", "pretty"}, key) {
			return authz.Target{}, false, bad
		}
	}
	return authz.Target{ClusterID: cluster, Namespace: ns, ClusterScoped: clusterScoped, Resource: info.APIGroup + "/" + info.Resource, Subresource: info.Subresource, Name: info.Name, Actions: []string{action}}, false, nil
}

func (t Target) Check(method, uri string) (authz.Target, error) {
	if t.Create != nil && !t.Prepare && method == "GET" && uri == "/_create_input" {
		for _, a := range t.Allowed {
			if slices.Contains(a.Actions, authz.ActionOperate) {
				return t.AuthorizationTarget(a), nil
			}
		}
		return authz.Target{}, errors.New("create input denied")
	}
	facts, discovery, err := requestFacts(t.ClusterID, method, uri, t.Create != nil)
	if err != nil {
		return facts, err
	}
	if t.Create != nil && facts.Resource == "/secrets" && method == "GET" {
		return facts, errors.New("Secret values require the dedicated channel")
	}
	if discovery {
		for _, allowed := range t.Allowed {
			if slices.Contains(allowed.Actions, authz.ActionRead) {
				return allowed, nil
			}
		}
		return facts, errors.New("metadata read is outside frozen access")
	}
	if t.Namespace != "" && (facts.ClusterScoped || facts.Namespace != t.Namespace) {
		return facts, errors.New("operation exceeds session namespace")
	}
	for _, allowed := range t.Allowed {
		if allowed.Resource == facts.Resource && (allowed.Namespace == facts.Namespace || !facts.ClusterScoped && allowed.Namespace == "*") && allowed.ClusterScoped == facts.ClusterScoped && slices.Contains(allowed.Actions, facts.Actions[0]) {
			if !t.Prepare && method == "GET" {
				u, _ := url.ParseRequestURI(uri)
				found := false
				for _, request := range t.Requests {
					planned, _ := url.ParseRequestURI(request.URI)
					if t.Create != nil && request.Method == "POST" {
						var object struct {
							Metadata struct {
								Name string `json:"name"`
							} `json:"metadata"`
						}
						if json.Unmarshal([]byte(request.Body), &object) == nil {
							planned.Path += "/" + object.Metadata.Name
						}
					}
					if planned.Path == u.Path || strings.TrimSuffix(planned.Path, "/scale") == u.Path {
						found = true
						break
					}
				}
				if !found {
					return facts, errors.New("read is outside planned objects")
				}
			}
			return facts, nil
		}
	}
	return facts, errors.New("operation exceeds frozen access")
}

func (t Target) AuthorizationTarget(facts authz.Target) authz.Target {
	if t.Create != nil && facts.Resource == "/secrets" && slices.Contains(facts.Actions, authz.ActionOperate) {
		facts.Resource = ""
	}
	return facts
}

func SameRequest(a, b model.OperationRequest) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}
