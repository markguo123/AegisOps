package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/authz"
	"github.com/k8s-ai/k8s-ai/internal/tools"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
)

// RemoteReadQuery is the versioned, exact read shared by API, Worker and Gateway.
// Continue is a public ledger reference; PageToken and UID are server-bound only.
type RemoteReadQuery struct {
	IncludeUsage  bool   `json:"includeUsage,omitempty"`
	Kind          string `json:"kind,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	FieldSelector string `json:"fieldSelector,omitempty"`
	Service       string `json:"service,omitempty"`
	Limit         int64  `json:"limit,omitempty"`
	Continue      string `json:"continue,omitempty"`
	PageToken     string `json:"pageCursor,omitempty"`
	Page          int    `json:"page,omitempty"`
	ExpiresAt     int64  `json:"expiresAt,omitempty"`
	Container     string `json:"container,omitempty"`
	Instance      string `json:"instance,omitempty"`
	TailLines     int64  `json:"tailLines,omitempty"`
	SinceSeconds  int64  `json:"sinceSeconds,omitempty"`
	UID           string `json:"uid,omitempty"`
	ObservationID string `json:"observationId,omitempty"`
	OwnerKind     string `json:"ownerKind,omitempty"`
	OwnerUID      string `json:"ownerUID,omitempty"`
}

func (q RemoteReadQuery) contract() (resourceContract, bool) {
	if q.Kind == "ReplicaSet" && q.OwnerKind == "Deployment" && q.OwnerUID != "" {
		for _, c := range resourceContracts {
			if c.kind == "ReplicaSet" {
				return c, true
			}
		}
	}
	return remoteContract(q.Kind)
}

func RemoteReadName(name string) bool {
	return name == "get_resource" || name == "list_resources" || name == "get_logs"
}

func remoteContract(kind string) (resourceContract, bool) {
	for _, c := range resourceContracts {
		switch c.kind {
		case "Pod", "Deployment", "StatefulSet", "DaemonSet", "Node", "Service", "EndpointSlice", "PersistentVolumeClaim", "PersistentVolume", "ConfigMap":
			if kind == c.kind {
				return c, true
			}
		}
	}
	return resourceContract{}, false
}

func RemoteReadKinds(list bool, disabled func(string) bool) []string {
	var kinds []string
	for _, c := range resourceContracts {
		if _, ok := remoteContract(c.kind); !ok || !list && c.read == nil {
			continue
		}
		if !(RemoteReadQuery{Kind: c.kind}).Disabled(map[bool]string{true: "list_resources", false: "get_resource"}[list], disabled) {
			kinds = append(kinds, c.kind)
		}
	}
	return kinds
}

func (q RemoteReadQuery) Disabled(tool string, disabled func(string) bool) bool {
	if disabled(tool) {
		return true
	}
	if tool == "get_logs" {
		return q.Instance == "previous" && disabled("get_previous_logs")
	}
	c, ok := q.contract()
	if !ok {
		return true
	}
	if tool == "get_resource" {
		return c.legacyGetDisable != "" && disabled(c.legacyGetDisable)
	}
	// A legacy generic list switch and a dedicated list switch both narrow access.
	return c.legacyListDisable != "" && disabled(c.legacyListDisable) || c.kind != "ConfigMap" && disabled("get_resources")
}

func (q RemoteReadQuery) Normalize(tool, defaultNamespace string) (RemoteReadQuery, error) {
	bad := func() (RemoteReadQuery, error) { return q, fmt.Errorf("invalid or unsupported structured read") }
	if !RemoteReadName(tool) {
		return bad()
	}
	if q.IncludeUsage && (q.Kind != "Node" || tool == "get_logs") {
		return bad()
	}
	if tool == "get_logs" {
		q.Kind = "Pod"
	}
	c, ok := q.contract()
	if !ok || tool == "get_resource" && c.read == nil {
		return bad()
	}
	if c.cluster {
		if q.Namespace != "" {
			return bad()
		}
	} else if q.Namespace == "" {
		q.Namespace = defaultNamespace
	}
	if !c.cluster && (tool != "list_resources" || q.Namespace != "*") && len(validation.IsDNS1123Label(q.Namespace)) != 0 {
		return bad()
	}
	if q.Page < 0 || q.Page > 50 || len(q.PageToken) > 8192 || len(q.Continue) > 256 {
		return bad()
	}
	if tool == "list_resources" {
		if q.OwnerKind != "" || q.OwnerUID != "" {
			if (q.Kind != "Pod" && q.Kind != "ReplicaSet") || q.Namespace == "*" || q.Namespace == "" || q.OwnerUID == "" || len(q.OwnerUID) > 256 {
				return bad()
			}
			switch q.OwnerKind {
			case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet":
			default:
				return bad()
			}
		}
		if q.Name != "" || q.Container != "" || q.Instance != "" || q.TailLines != 0 || q.SinceSeconds != 0 || q.UID != "" || q.ObservationID != "" {
			return bad()
		}
		if q.Limit == 0 {
			q.Limit = 50
		}
		if q.Limit < 1 || q.Limit > 200 {
			return bad()
		}
		selector, err := labels.Parse(q.LabelSelector)
		if err != nil {
			return bad()
		}
		if q.Service != "" {
			if q.Kind != "EndpointSlice" || len(validation.IsDNS1035Label(q.Service)) != 0 {
				return bad()
			}
			reqs, _ := labels.SelectorFromSet(labels.Set{"kubernetes.io/service-name": q.Service}).Requirements()
			selector = selector.Add(reqs...)
			q.Service = ""
		}
		q.LabelSelector = selector.String()
		fs, err := fields.ParseSelector(q.FieldSelector)
		if err != nil {
			return bad()
		}
		for _, r := range fs.Requirements() {
			if r.Field != "metadata.name" && (r.Field != "metadata.namespace" || c.cluster) {
				return bad()
			}
		}
		q.FieldSelector = fs.String()
	} else {
		if q.OwnerKind != "" || q.OwnerUID != "" {
			return bad()
		}
		if len(validation.IsDNS1123Subdomain(q.Name)) != 0 || q.LabelSelector != "" || q.FieldSelector != "" || q.Service != "" || q.Limit != 0 || q.Continue != "" || q.PageToken != "" || q.Page != 0 || q.ExpiresAt != 0 {
			return bad()
		}
		if tool == "get_resource" {
			if q.Container != "" || q.Instance != "" || q.TailLines != 0 || q.SinceSeconds != 0 || q.UID != "" || q.ObservationID != "" {
				return bad()
			}
		} else {
			if q.Instance != "current" && q.Instance != "previous" {
				return bad()
			}
			if q.Container != "" && len(validation.IsDNS1123Label(q.Container)) != 0 {
				return bad()
			}
			if q.TailLines == 0 {
				q.TailLines = 100
			}
			if q.TailLines < 1 || q.TailLines > 5000 || q.SinceSeconds < 0 || q.SinceSeconds > 604800 {
				return bad()
			}
		}
	}
	return q, nil
}

func (q RemoteReadQuery) Target(tool, cluster string) authz.Target {
	c, _ := q.contract()
	action := authz.ActionRead
	sub := ""
	if tool == "get_logs" {
		action = authz.ActionLogs
		sub = "log"
	}
	return authz.Target{ClusterID: cluster, Namespace: q.Namespace, ClusterScoped: c.cluster, Resource: c.resource, Name: q.Name, Subresource: sub, Actions: []string{action}}
}

func (q RemoteReadQuery) URI(tool string) string {
	c, _ := q.contract()
	group, res, _ := strings.Cut(c.resource, "/")
	path := "/api/v1"
	if group != "" {
		path = "/apis/" + group + "/v1"
	}
	if !c.cluster && q.Namespace != "*" {
		path += "/namespaces/" + q.Namespace
	}
	path += "/" + res
	values := url.Values{}
	if tool == "list_resources" {
		values.Set("limit", strconv.FormatInt(q.Limit, 10))
		if q.LabelSelector != "" {
			values.Set("labelSelector", q.LabelSelector)
		}
		if q.FieldSelector != "" {
			values.Set("fieldSelector", q.FieldSelector)
		}
		if q.PageToken != "" {
			values.Set("continue", q.PageToken)
		}
	} else {
		path += "/" + q.Name
	}
	if tool == "get_logs" {
		path += "/log"
		if q.Container != "" {
			values.Set("container", q.Container)
		}
		values.Set("tailLines", strconv.FormatInt(q.TailLines, 10))
		values.Set("limitBytes", "65537")
		if q.Instance == "previous" {
			values.Set("previous", "true")
		}
		if q.SinceSeconds > 0 {
			values.Set("sinceSeconds", strconv.FormatInt(q.SinceSeconds, 10))
		}
	}
	if len(values) > 0 {
		path += "?" + values.Encode()
	}
	return path
}

// ExecuteRemoteRead reuses existing safe projections. Network enforcement is in
// the frozen exact Gateway channel, including attempted related object reads.
func ExecuteRemoteRead(ctx context.Context, reader Reader, tool string, q RemoteReadQuery) (tools.ToolResult, string, error) {
	raw, _ := json.Marshal(q)
	if tool == "get_resource" {
		c, ok := remoteContract(q.Kind)
		if !ok || c.read == nil {
			return tools.ToolResult{}, "", fmt.Errorf("unsupported kind")
		}
		result, err := c.read(base{reader}).Execute(ctx, raw)
		return result, "", err
	}
	if tool == "get_logs" {
		raw, _ = json.Marshal(map[string]any{"namespace": q.Namespace, "pod": q.Name, "container": q.Container, "instance": q.Instance, "tailLines": q.TailLines, "sinceSeconds": strconv.FormatInt(q.SinceSeconds, 10)})
		if q.SinceSeconds == 0 {
			var args map[string]any
			_ = json.Unmarshal(raw, &args)
			delete(args, "sinceSeconds")
			raw, _ = json.Marshal(args)
		}
		result, err := (&logsTool{base: base{reader}}).Execute(ctx, raw)
		return result, "", err
	}
	c, _ := q.contract()
	pages, ok := reader.(resourcePageReader)
	if !ok {
		return tools.ToolResult{}, "", fmt.Errorf("page reader unavailable")
	}
	ns := q.Namespace
	if ns == "*" {
		ns = ""
	}
	obj, err := pages.ListResourcePage(ctx, c.resource, ns, metav1.ListOptions{Limit: q.Limit, LabelSelector: q.LabelSelector, FieldSelector: q.FieldSelector, Continue: q.PageToken})
	if err != nil {
		return readError(err), "", nil
	}
	metadata, err := meta.ListAccessor(obj)
	if err != nil {
		return tools.ToolResult{}, "", err
	}
	objects, err := meta.ExtractList(obj)
	if err != nil {
		return tools.ToolResult{}, "", err
	}
	items := make([]map[string]any, 0, len(objects))
	for _, obj := range objects {
		m, err := meta.Accessor(obj)
		if err != nil {
			return tools.ToolResult{}, "", err
		}
		data := resourceListSummary(obj)
		data["name"], data["namespace"], data["uid"], data["resourceVersion"] = m.GetName(), m.GetNamespace(), m.GetUID(), m.GetResourceVersion()
		data["ownerReferences"] = m.GetOwnerReferences()
		items = append(items, data)
	}
	data := map[string]any{"kind": q.Kind + "List", "items": items, "count": len(items), "hasMore": metadata.GetContinue() != "", "namespace": q.Namespace, "limit": q.Limit, "page": q.Page + 1}
	next := metadata.GetContinue()
	if next != "" {
		data["incomplete"] = true
		if q.Page >= 49 {
			data["pageBudgetExceeded"] = true
			next = ""
		}
		if len(next) > 8192 {
			data["continuationUnavailable"] = true
			next = ""
		}
	}
	return tools.ToolResult{Data: data, Text: fmt.Sprintf("%s page: %d items", q.Kind, len(items))}, next, nil
}
