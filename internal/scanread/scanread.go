// Package scanread defines bounded, credential-free aggregate read targets.
package scanread

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"k8s.io/apimachinery/pkg/util/validation"
)

const MaxRequests = 512

type Query struct {
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
}

type Target struct {
	ScanRunID string `json:"scanRunId"`
	ClusterID string `json:"clusterId"`
	Tool      string `json:"tool"`
	Query     Query  `json:"query"`
	// Allowed contains API-authorized resource keys. Permissions are rechecked per request.
	Allowed      []string          `json:"allowed"`
	ExactPrimary bool              `json:"exactPrimary,omitempty"`
	History      *model.ScanResult `json:"history,omitempty"`
}

type Resource struct {
	Group, Version, Name string
	Cluster              bool
}

var Resources = []Resource{
	{"", "v1", "secrets", false},
	{"", "v1", "pods", false}, {"", "v1", "services", false}, {"", "v1", "endpoints", false},
	{"", "v1", "events", false}, {"", "v1", "configmaps", false}, {"", "v1", "persistentvolumeclaims", false},
	{"", "v1", "nodes", true}, {"", "v1", "persistentvolumes", true}, {"", "v1", "namespaces", true},
	{"apps", "v1", "deployments", false}, {"apps", "v1", "replicasets", false}, {"apps", "v1", "statefulsets", false}, {"apps", "v1", "daemonsets", false},
	{"batch", "v1", "jobs", false}, {"batch", "v1", "cronjobs", false},
	{"discovery.k8s.io", "v1", "endpointslices", false}, {"networking.k8s.io", "v1", "ingresses", false}, {"networking.k8s.io", "v1", "networkpolicies", false},
	{"storage.k8s.io", "v1", "storageclasses", true}, {"storage.k8s.io", "v1", "volumeattachments", true},
	{"autoscaling", "v2", "horizontalpodautoscalers", false}, {"policy", "v1", "poddisruptionbudgets", false},
	{"rbac.authorization.k8s.io", "v1", "roles", false}, {"rbac.authorization.k8s.io", "v1", "rolebindings", false},
	{"rbac.authorization.k8s.io", "v1", "clusterroles", true}, {"rbac.authorization.k8s.io", "v1", "clusterrolebindings", true},
	{"metrics.k8s.io", "v1beta1", "nodes", true},
}

func Name(name string) bool {
	return name == "scan_cluster" || name == "diagnose_resource" || name == "node_metrics"
}

func (q Query) Normalize(tool, namespace string) (Query, error) {
	bad := errors.New("invalid aggregate read query")
	if !Name(tool) {
		return q, bad
	}
	if q.Namespace == "" && q.Kind != "Node" && tool != "node_metrics" {
		q.Namespace = namespace
	}
	if q.Namespace != "" && len(validation.IsDNS1123Label(q.Namespace)) != 0 {
		return q, bad
	}
	if tool == "scan_cluster" {
		if q.Kind != "" || q.Name != "" {
			return q, bad
		}
		return q, nil
	}
	if tool == "node_metrics" {
		if q.Namespace != "" || q.Kind != "" {
			return q, bad
		}
		if q.Name != "" && len(validation.IsDNS1123Subdomain(q.Name)) != 0 {
			return q, bad
		}
		return q, nil
	}
	if !slices.Contains([]string{"Pod", "Node", "Deployment", "StatefulSet", "DaemonSet"}, q.Kind) || len(validation.IsDNS1123Subdomain(q.Name)) != 0 {
		return q, bad
	}
	if q.Kind == "Node" && q.Namespace != "" || q.Kind != "Node" && q.Namespace == "" {
		return q, bad
	}
	return q, nil
}

func (q Query) Primary(tool, cluster string) authz.Target {
	r := "/pods"
	if tool == "node_metrics" {
		r = "metrics.k8s.io/nodes"
	} else {
		switch q.Kind {
		case "Node":
			r = "/nodes"
		case "Deployment":
			r = "apps/deployments"
		case "StatefulSet":
			r = "apps/statefulsets"
		case "DaemonSet":
			r = "apps/daemonsets"
		}
	}
	ns := q.Namespace
	clusterScoped := q.Kind == "Node" || tool == "node_metrics"
	if ns == "" && !clusterScoped {
		ns = "*"
	}
	return authz.Target{ClusterID: cluster, Namespace: ns, ClusterScoped: clusterScoped, Resource: r, Name: q.Name, Actions: []string{authz.ActionRead}}
}

func (r Resource) Key() string { return r.Group + "/" + r.Name }

// RequestTarget parses the actual HTTP request without accepting caller-selected GVRs.
// Discovery is limited to the version endpoint used by ScanService.
func (t Target) RequestTarget(method, uri string) (authz.Target, bool, error) {
	bad := errors.New("request exceeds aggregate read target")
	u, err := url.ParseRequestURI(uri)
	if err != nil || method != http.MethodGet || u.IsAbs() || u.RawPath != "" || u.ForceQuery || strings.Contains(u.Path, "//") || strings.Contains(u.Path, "..") {
		return authz.Target{}, false, bad
	}
	if u.Path == "/version" {
		q, e := url.ParseQuery(u.RawQuery)
		if e != nil || len(q) > 1 || len(q) == 1 && (len(q["timeout"]) != 1 || q.Get("timeout") != "15s") {
			return authz.Target{}, false, bad
		}
		return t.Query.Primary(t.Tool, t.ClusterID), true, nil
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	group, version := "", ""
	if len(parts) >= 3 && parts[0] == "api" {
		version, parts = parts[1], parts[2:]
	} else if len(parts) >= 4 && parts[0] == "apis" {
		group, version, parts = parts[1], parts[2], parts[3:]
	} else {
		return authz.Target{}, false, bad
	}
	ns := ""
	if len(parts) >= 3 && parts[0] == "namespaces" {
		ns, parts = parts[1], parts[2:]
	}
	logRead := len(parts) == 3 && parts[0] == "pods" && parts[2] == "log" && group == "" && version == "v1"
	if len(parts) < 1 || len(parts) > 2 && !logRead {
		return authz.Target{}, false, bad
	}
	name := ""
	if len(parts) >= 2 {
		name = parts[1]
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return authz.Target{}, false, bad
		}
	}
	var resource *Resource
	for _, r := range Resources {
		if r.Group == group && r.Version == version && r.Name == parts[0] {
			copy := r
			resource = &copy
			break
		}
	}
	if resource == nil || !slices.Contains(t.Allowed, resource.Key()) || resource.Cluster && ns != "" || !resource.Cluster && t.Query.Namespace != "" && ns != t.Query.Namespace {
		return authz.Target{}, false, bad
	}
	if resource.Name == "secrets" && name != "" {
		return authz.Target{}, false, bad
	}
	primary := t.Query.Primary(t.Tool, t.ClusterID)
	if t.ExactPrimary && resource.Key() == primary.Resource && name != primary.Name {
		return authz.Target{}, false, bad
	}
	if ns != "" && len(validation.IsDNS1123Label(ns)) != 0 {
		return authz.Target{}, false, bad
	}
	if t.Tool == "node_metrics" && resource.Key() != "metrics.k8s.io/nodes" && resource.Key() != "/nodes" {
		return authz.Target{}, false, bad
	}
	if t.Tool == "node_metrics" && t.Query.Name != "" && name != "" && name != t.Query.Name {
		return authz.Target{}, false, bad
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return authz.Target{}, false, bad
	}
	if logRead {
		if !slices.Contains(t.Allowed, "/pods/log") || ns == "" {
			return authz.Target{}, false, bad
		}
		for key, values := range query {
			if len(values) != 1 {
				return authz.Target{}, false, bad
			}
			switch key {
			case "timeout":
				if values[0] != "15s" {
					return authz.Target{}, false, bad
				}
			case "container":
				if len(validation.IsDNS1123Label(values[0])) != 0 {
					return authz.Target{}, false, bad
				}
			case "tailLines":
				n, e := strconv.Atoi(values[0])
				if e != nil || n < 1 || n > 5000 {
					return authz.Target{}, false, bad
				}
			case "limitBytes":
				n, e := strconv.Atoi(values[0])
				if e != nil || n < 1 || n > 65536 {
					return authz.Target{}, false, bad
				}
			case "sinceSeconds":
				n, e := strconv.Atoi(values[0])
				if e != nil || n < 0 || n > 604800 {
					return authz.Target{}, false, bad
				}
			case "timestamps", "previous":
				if values[0] != "true" && values[0] != "false" {
					return authz.Target{}, false, bad
				}
			default:
				return authz.Target{}, false, bad
			}
		}
		if query.Get("limitBytes") == "" || query.Get("container") == "" {
			return authz.Target{}, false, bad
		}
		return authz.Target{ClusterID: t.ClusterID, Namespace: ns, Resource: "/pods", Name: name, Subresource: "log", Actions: []string{authz.ActionLogs}}, false, nil
	}
	for key, values := range query {
		if len(values) != 1 {
			return authz.Target{}, false, bad
		}
		switch key {
		case "timeout":
			if values[0] != "15s" {
				return authz.Target{}, false, bad
			}
		case "resourceVersion":
			if values[0] != "0" {
				return authz.Target{}, false, bad
			}
		case "limit":
			n, e := strconv.Atoi(values[0])
			if e != nil || n < 1 || n > 500 {
				return authz.Target{}, false, bad
			}
		case "continue":
			if len(values[0]) > 8192 {
				return authz.Target{}, false, bad
			}
		case "fieldSelector", "labelSelector":
			if len(values[0]) > 4096 {
				return authz.Target{}, false, bad
			}
		default:
			return authz.Target{}, false, bad
		}
	}
	if name != "" && (len(query) > 1 || len(query) == 1 && query.Get("timeout") == "") {
		return authz.Target{}, false, bad
	}
	if ns == "" && !resource.Cluster {
		ns = "*"
	}
	return authz.Target{ClusterID: t.ClusterID, Namespace: ns, ClusterScoped: resource.Cluster, Resource: resource.Key(), Name: name, Actions: []string{authz.ActionRead}}, false, nil
}
