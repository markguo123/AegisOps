package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/k8s-ai/k8s-ai/internal/executor"
)

// uidCheckRunner 按调用次序返回预设对象状态：第一次是删除前，第二次是删除后。
type uidCheckRunner struct {
	fakeWriteRunner
	states []executor.ObjectStatus
	calls  int
}

func (r *uidCheckRunner) GetObjectStatus(context.Context, executor.ObjectRef) (executor.ObjectStatus, error) {
	idx := r.calls
	r.calls++
	if idx >= len(r.states) {
		idx = len(r.states) - 1
	}
	return r.states[idx], nil
}

func executeDelete(t *testing.T, r WriteRunner, command string) ToolResult {
	t.Helper()
	ts := NewWriteTools(r)
	tr, err := ts[0].Execute(context.Background(), json.RawMessage(`{"command":`+mustJSONString(command)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func uidCheckOf(t *testing.T, tr ToolResult) map[string]any {
	t.Helper()
	res, ok := tr.Data.(executor.Result)
	if !ok {
		t.Fatalf("Data type = %T", tr.Data)
	}
	check, ok := res.Verification["uid_check"].(map[string]any)
	if !ok {
		t.Fatalf("uid_check missing: %+v", res.Verification)
	}
	return check
}

func TestDestroyUIDCheckDestroyed(t *testing.T) {
	r := &uidCheckRunner{states: []executor.ObjectStatus{
		{Found: true, UID: "uid-a"},
		{Found: false},
	}}
	tr := executeDelete(t, r, "kubectl delete pvc data-mysql-0 -n production")
	check := uidCheckOf(t, tr)
	if check["status"] != "destroyed" || check["uid_before"] != "uid-a" {
		t.Fatalf("check = %+v", check)
	}
	if !strings.Contains(tr.Text, "UID 校验") || !strings.Contains(tr.Text, "销毁已生效") {
		t.Fatalf("Text 未披露 UID 校验: %q", tr.Text)
	}
}

func TestDestroyUIDCheckRecreated(t *testing.T) {
	r := &uidCheckRunner{states: []executor.ObjectStatus{
		{Found: true, UID: "uid-a"},
		{Found: true, UID: "uid-b"},
	}}
	tr := executeDelete(t, r, "kubectl delete pvc data-mysql-0 -n production")
	check := uidCheckOf(t, tr)
	if check["status"] != "recreated" || check["uid_after"] != "uid-b" {
		t.Fatalf("check = %+v", check)
	}
	if !strings.Contains(tr.Text, "重建") {
		t.Fatalf("Text 未披露重建: %q", tr.Text)
	}
}

func TestDestroyUIDCheckUnchanged(t *testing.T) {
	r := &uidCheckRunner{states: []executor.ObjectStatus{
		{Found: true, UID: "uid-a"},
		{Found: true, UID: "uid-a"},
	}}
	tr := executeDelete(t, r, "kubectl delete namespace staging")
	check := uidCheckOf(t, tr)
	if check["status"] != "unchanged" {
		t.Fatalf("check = %+v", check)
	}
	if !strings.Contains(tr.Text, "删除未生效") {
		t.Fatalf("Text 未披露未生效: %q", tr.Text)
	}
}

func TestDestroyUIDCheckSkippedForNonDestroy(t *testing.T) {
	r := &uidCheckRunner{states: []executor.ObjectStatus{{Found: true, UID: "uid-a"}}}
	tr := executeDelete(t, r, "kubectl delete pod web-0 -n production")
	res := tr.Data.(executor.Result)
	if _, exists := res.Verification["uid_check"]; exists {
		t.Fatalf("pod delete 不应触发销毁类 UID 校验: %+v", res.Verification)
	}
	if r.calls != 0 {
		t.Fatalf("non-destroy should not read object status, calls = %d", r.calls)
	}
}

func TestDestroyUIDCheckWithoutReader(t *testing.T) {
	tr := executeDelete(t, &fakeWriteRunner{}, "kubectl delete pvc data-mysql-0 -n production")
	res := tr.Data.(executor.Result)
	if _, exists := res.Verification["uid_check"]; exists {
		t.Fatalf("读取器不可用时不应伪造校验: %+v", res.Verification)
	}
}