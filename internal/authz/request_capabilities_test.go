package authz

import (
	"reflect"
	"testing"
)

func TestRequestedActions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		choices []RequestCapability
		want    []string
	}{
		{"diagnosis", []RequestCapability{RequestDiagnose}, []string{ActionRead, ActionLogs}},
		{"operate does not include logs", []RequestCapability{RequestOperate}, []string{ActionRead, ActionOperate}},
		{"exec includes mutation dependency", []RequestCapability{RequestExec}, []string{ActionRead, ActionOperate, ActionExec}},
		{"union", []RequestCapability{RequestExec, RequestDiagnose, RequestOperate}, []string{ActionRead, ActionLogs, ActionOperate, ActionExec}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RequestedActions(tc.choices)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestRequestedActionsRejectsEscalation(t *testing.T) {
	for _, choices := range [][]RequestCapability{
		nil, {RequestDiagnose, RequestDiagnose}, {"destroy"}, {"shell"},
		{"secret.read"}, {"admin"}, {"*"}, {"read"}, {RequestDiagnose, "destroy"},
	} {
		if got, err := RequestedActions(choices); err == nil || got != nil {
			t.Fatalf("accepted %v: %v, %v", choices, got, err)
		}
	}
}
