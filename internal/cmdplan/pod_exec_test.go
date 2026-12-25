package cmdplan

import "testing"

func TestParseKubectlExecKeepsRemoteArguments(t *testing.T) {
	command := "kubectl -n orders exec api-0 -c app -- sh -c 'printf x > /tmp/check' '' --server=remote"
	request, matched, err := ParseKubectlExec(command)
	if !matched || err != nil {
		t.Fatalf("native exec did not parse: matched=%v err=%v", matched, err)
	}
	want := []string{"sh", "-c", "printf x > /tmp/check", "", "--server=remote"}
	if request.Namespace != "orders" || request.Pod != "api-0" || request.Container != "app" || len(request.Argv) != len(want) {
		t.Fatalf("unexpected parsed request: %+v", request)
	}
	for i, arg := range want {
		if request.Argv[i] != arg {
			t.Fatalf("argv[%d] = %q, want %q", i, request.Argv[i], arg)
		}
	}
	for _, command := range []string{
		"kubectl -n orders exec api-0 -it -- sh",
		"kubectl -n orders exec api-0 -- df > output",
		"kubectl -n orders exec api-0 --server=other -- df",
	} {
		if _, _, err := ParseKubectlExec(command); err == nil {
			t.Errorf("accepted invalid outer invocation %q", command)
		}
	}
}

func TestKubectlExecCommandRendersFrozenRequest(t *testing.T) {
	cases := []struct {
		name string
		req  PodExecRequest
		want string
	}{
		{"plain", PodExecRequest{Namespace: "test-complex", Pod: "api-server-6c4c98878b-2wbxz", Container: "api", Argv: []string{"ls", "-la", "/root"}}, "kubectl exec -n test-complex api-server-6c4c98878b-2wbxz -c api -- ls -la /root"},
		{"spaces", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"sh", "-c", "printf x > /tmp/check"}}, "kubectl exec -n default p -- sh -c 'printf x > /tmp/check'"},
		{"quotes", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"echo", "it's"}}, `kubectl exec -n default p -- echo 'it'\''s'`},
		{"dollar", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"env", "$HOME"}}, "kubectl exec -n default p -- env '$HOME'"},
		{"non-ascii", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"cat", "/tmp/日志"}}, "kubectl exec -n default p -- cat '/tmp/日志'"},
		{"empty arg", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"true", ""}}, "kubectl exec -n default p -- true ''"},
		{"empty container omitted", PodExecRequest{Namespace: "default", Pod: "p", Argv: []string{"id"}}, "kubectl exec -n default p -- id"},
	}
	for _, tc := range cases {
		if got := KubectlExecCommand(tc.req); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
