package requestset

import "testing"

func TestKubectlNativeTimeout(t *testing.T) {
	for _, v := range []string{"32s", "1m", "500ms"} {
		if _, err := Facts("GET", "/api?timeout="+v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, v := range []string{"61s", "-1s", "garbage"} {
		if _, err := Facts("GET", "/api?timeout="+v); err == nil {
			t.Errorf("accepted %s", v)
		}
	}
}
func TestNamedNamespaceResource(t *testing.T) {
	f, err := Facts("GET", "/api/v1/namespaces/default")
	if err != nil || f.Resource != "namespaces" || f.Name != "default" || f.Namespace != "" {
		t.Fatalf("%+v %v", f, err)
	}
}
