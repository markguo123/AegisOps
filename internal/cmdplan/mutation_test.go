package cmdplan

import "testing"

func TestControlledMutationUsesLiteralProgram(t *testing.T) {
	for _, command := range []string{`kubectl patch deploy/api -n prod --type=merge -p '{"spec":{"replicas":2}}'`, `kubectl label pod/api -n prod a=b && kubectl annotate pod/api -n prod note=checked`, `kubectl delete pod/api -n prod --wait=true`} {
		program, err := ControlledProgram(command)
		if err != nil {
			t.Fatal(command, err)
		}
		canonical := RenderProgram(program)
		again, err := ControlledProgram(canonical)
		if err != nil || RenderProgram(again) != canonical {
			t.Fatal("unstable command", canonical, err)
		}
	}
	for _, command := range []string{`kubectl patch deploy/api -p "$(cat file)"`, `kubectl patch deploy/api --patch-file=file`, `kubectl label pod/api a=b; curl https://host`, `kubectl delete pod/api --kubeconfig=other`, `kubectl apply -f manifest.yaml`, `kubectl exec pod -- id`} {
		if _, err := ControlledProgram(command); err == nil {
			t.Fatal("unsafe program accepted", command)
		}
	}
}
