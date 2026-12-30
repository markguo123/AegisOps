package operationplan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/cmdplan"
	"github.com/k8s-ai/k8s-ai/internal/manifestx"
	"github.com/k8s-ai/k8s-ai/internal/requestset"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type StaticMapper struct{}

func (StaticMapper) MappingFor(gvk schema.GroupVersionKind) (manifestx.Mapping, error) {
	if gvk.Kind == "Secret" && gvk.Group == "" && gvk.Version == "v1" {
		return manifestx.Mapping{Resource: schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, Scope: manifestx.ScopeNamespaced}, nil
	}
	set, _, err := requestset.Derive(cmdplan.Analyze("kubectl get "+strings.ToLower(gvk.Kind)), "default")
	if err != nil {
		return manifestx.Mapping{}, err
	}
	for _, rule := range set.Requests {
		if rule.Purpose != requestset.PurposePrimary {
			continue
		}
		if rule.Group != gvk.Group || rule.Version != gvk.Version {
			return manifestx.Mapping{}, fmt.Errorf("resource version is outside the platform catalog")
		}
		scope := manifestx.ScopeNamespaced
		if rule.Scope == requestset.ScopeCluster {
			scope = manifestx.ScopeCluster
		}
		return manifestx.Mapping{Resource: schema.GroupVersionResource{Group: rule.Group, Version: rule.Version, Resource: rule.Resource}, Scope: scope}, nil
	}
	return manifestx.Mapping{}, fmt.Errorf("resource mapping unavailable")
}

func (c CreateSpec) Parse(namespace string) ([]manifestx.Object, string, error) {
	objects, err := manifestx.Parse(c.Manifest, manifestx.Options{Policy: c.Policy, Limits: c.Limits, Mapper: StaticMapper{}, DefaultNamespace: namespace, SecretAccess: c.SecretAccess})
	if err != nil || manifestx.HasErrors(objects) {
		return nil, "", fmt.Errorf("creation manifest did not pass policy validation")
	}
	parts := make([]string, 0, len(objects))
	for i := range objects {
		raw, _ := json.Marshal(objects[i].Content())
		parts = append(parts, string(raw))
	}
	return objects, strings.Join(parts, "\n---\n"), nil
}

func (t Target) AskInputs() ([]string, error) {
	if t.Create == nil {
		return nil, nil
	}
	objects, _, err := t.Create.Parse(t.Namespace)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, o := range objects {
		for _, k := range o.SecretKeys {
			if k.Ask {
				keys = append(keys, o.Namespace+"/"+o.Name+"/"+k.Key)
			}
		}
	}
	return keys, nil
}
