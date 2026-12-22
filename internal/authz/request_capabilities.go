package authz

import "github.com/k8s-ai/k8s-ai/internal/store"

// RequestCapability is a user-facing choice, never a role or an arbitrary action.
type RequestCapability string

const (
	RequestDiagnose RequestCapability = "diagnose"
	RequestOperate  RequestCapability = "operate"
	RequestExec     RequestCapability = "exec"
)

// RequestedActions computes the complete dependency closure for a self-service
// request. Callers must still authorize the concrete target and duration; this
// function neither checks existing coverage nor grants access.
// Empty choices are rejected: the UI must submit its default explicitly.
func RequestedActions(choices []RequestCapability) ([]string, error) {
	values := make([]string, 0, len(choices))
	for _, choice := range choices {
		values = append(values, string(choice))
	}
	return store.RequestActions(values)
}
