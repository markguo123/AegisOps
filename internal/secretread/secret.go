package secretread

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	ktools "github.com/k8s-ai/k8s-ai/internal/tools/k8s"
	"golang.org/x/crypto/nacl/box"
	"k8s.io/apimachinery/pkg/util/validation"
)

var ErrNotReady = errors.New("secret consumer not ready")

type Query struct {
	Namespace     string   `json:"namespace"`
	Name          string   `json:"name,omitempty"`
	Keys          []string `json:"keys,omitempty"`
	Reason        string   `json:"reason,omitempty"`
	Operation     string   `json:"operation,omitempty"`
	ExposeToModel bool     `json:"expose_to_model,omitempty"`
	Pod           string   `json:"pod,omitempty"`
	Container     string   `json:"container,omitempty"`
	ConfigMap     string   `json:"configmap,omitempty"`
	ConfigKey     string   `json:"config_key,omitempty"`
	PodVersion    string   `json:"pod_version,omitempty"`
	ConfigVersion string   `json:"config_version,omitempty"`
}
type Target struct {
	ClusterID string `json:"clusterId"`
	Info      bool   `json:"info,omitempty"`
	Query     Query  `json:"query"`
}
type Consumer = model.SecretConsumer
type Delivery struct {
	Ciphertext string            `json:"ciphertext"`
	Recipient  string            `json:"recipient"`
	Result     *tools.ToolResult `json:"result"`
}

func (q Query) Normalize(info bool, namespace string) (Query, error) {
	if q.Namespace == "" {
		q.Namespace = namespace
	}
	if len(validation.IsDNS1123Label(q.Namespace)) != 0 || q.Name != "" && len(validation.IsDNS1123Subdomain(q.Name)) != 0 {
		return q, errors.New("invalid Secret target")
	}
	if info {
		if len(q.Keys) != 0 || q.Reason != "" || q.Operation != "" || q.ExposeToModel || q.Pod != "" || q.ConfigMap != "" || q.Container != "" || q.ConfigKey != "" || q.PodVersion != "" || q.ConfigVersion != "" {
			return q, errors.New("unsupported metadata arguments")
		}
		return q, nil
	}
	raw, _ := json.Marshal(q)
	if err := ktools.ValidateSecretValueArguments(raw); err != nil {
		return q, err
	}
	return q, nil
}

func (t Target) URI() string {
	path := "/api/v1/namespaces/" + t.Query.Namespace + "/secrets"
	if !t.Info {
		path += "/" + t.Query.Name
	}
	return path
}
func (t Target) Access() authz.Target {
	action := authz.ActionRead
	if !t.Info {
		action = authz.ActionSecretRead
	}
	return authz.Target{ClusterID: t.ClusterID, Namespace: t.Query.Namespace, Resource: "/secrets", Name: t.Query.Name, Actions: []string{action}}
}
func (t Target) Check(uri string) (authz.Target, error) {
	u, err := url.ParseRequestURI(uri)
	if err != nil || u.IsAbs() || u.RawPath != "" {
		return authz.Target{}, errors.New("invalid Secret URI")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return authz.Target{}, err
	}
	for key, values := range query {
		if key != "resourceVersion" || len(values) != 1 || values[0] != "0" {
			return authz.Target{}, errors.New("unsupported Secret query")
		}
	}
	if u.Path == t.URI() {
		return t.Access(), nil
	}
	if !t.Info && t.Query.Operation == "compare_config" {
		for _, item := range []struct{ resource, name string }{{"pods", t.Query.Pod}, {"configmaps", t.Query.ConfigMap}} {
			if item.name != "" && u.Path == "/api/v1/namespaces/"+t.Query.Namespace+"/"+item.resource+"/"+item.name {
				return authz.Target{ClusterID: t.ClusterID, Namespace: t.Query.Namespace, Resource: "/" + item.resource, Name: item.name, Actions: []string{authz.ActionRead}}, nil
			}
		}
	}
	return authz.Target{}, errors.New("Secret request exceeds approved scope")
}

func NewReceiver() (*[32]byte, string, error) {
	public, private, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", err
	}
	return private, base64.StdEncoding.EncodeToString(public[:]), nil
}
func PublicKey(value string) (*[32]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("invalid temporary public key")
	}
	var key [32]byte
	copy(key[:], raw)
	return &key, nil
}

type plaintext struct {
	Binding         string   `json:"binding"`
	ModelOnly       any      `json:"modelOnly"`
	SensitiveValues []string `json:"sensitiveValues"`
}

func Seal(recipient, binding string, result tools.ToolResult) (string, error) {
	key, err := PublicKey(recipient)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(plaintext{Binding: binding, ModelOnly: result.ModelOnly, SensitiveValues: result.SensitiveValues})
	if err != nil {
		return "", err
	}
	defer clear(raw)
	sealed, err := box.SealAnonymous(nil, raw, key, rand.Reader)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}
func Open(private *[32]byte, recipient, binding, ciphertext string, result tools.ToolResult) (tools.ToolResult, error) {
	public, err := PublicKey(recipient)
	if err != nil {
		return tools.ToolResult{}, err
	}
	sealed, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil || len(sealed) > 96<<10 {
		return tools.ToolResult{}, errors.New("invalid temporary payload")
	}
	raw, ok := box.OpenAnonymous(nil, sealed, public, private)
	if !ok {
		return tools.ToolResult{}, errors.New("temporary payload authentication failed")
	}
	defer clear(raw)
	var value plaintext
	if json.Unmarshal(raw, &value) != nil || value.Binding != binding {
		return tools.ToolResult{}, fmt.Errorf("temporary payload binding mismatch")
	}
	result.ModelOnly = value.ModelOnly
	result.SensitiveValues = value.SensitiveValues
	return result, nil
}

func Name(tool string) bool { return tool == "get_secret_info" || tool == "get_secret_value" }
func Enabled(access string) bool {
	return strings.EqualFold(strings.TrimSpace(access), "read_on_demand")
}
