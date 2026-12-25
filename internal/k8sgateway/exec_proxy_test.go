package k8sgateway

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

type execAuthorityFunc func(*http.Request) (ExecProxyAccess, error)

func (f execAuthorityFunc) AuthorizeExec(r *http.Request) (ExecProxyAccess, error) { return f(r) }
func execAccessForTest(server string) ExecProxyAccess {
	bytes, _ := json.Marshal([]string{"id"})
	sum := sha256.Sum256(bytes)
	return ExecProxyAccess{LeaseID: "lease", ClusterID: "cluster", Namespace: "prod", Pod: "pod", PodUID: "pod-uid", Container: "app", ContainerID: "containerd://instance", ArgvDigest: hex.EncodeToString(sum[:]), ExpiresAt: time.Now().Add(time.Minute), Config: &rest.Config{Host: server, BearerToken: "upstream-token"}, Validate: func(context.Context) error { return nil }, Admit: func(context.Context) error { return nil }}
}

const execTestPath = "/gateway/v1/clusters/cluster/api/v1/namespaces/prod/pods/pod/exec"
const execTestQuery = "container=app&command=id&stdin=false&tty=false&stdout=true&stderr=true"

func TestExecProxyUpgradeAndRevoke(t *testing.T) {
	targetError := make(chan string, 2)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/prod/pods/pod/exec" || r.Header.Get("Authorization") != "Bearer upstream-token" || r.Header.Get("Impersonate-User") != "" {
			targetError <- fmt.Sprintf("unexpected target request path=%s", r.URL.Path)
			w.WriteHeader(403)
			return
		}
		conn, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buffer.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = buffer.Flush()
		_, _ = io.Copy(conn, buffer)
	}))
	defer backend.Close()
	registry := NewStreamRegistry()
	defer registry.Close()
	access := execAccessForTest(backend.URL)
	proxy := httptest.NewServer(ExecProxy{Authority: execAuthorityFunc(func(*http.Request) (ExecProxyAccess, error) { return access, nil }), Streams: registry})
	defer proxy.Close()
	parsed, _ := url.Parse(proxy.URL)
	conn, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = fmt.Fprintf(conn, "GET %s?%s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nAuthorization: Bearer caller-token\r\nImpersonate-User: admin\r\n\r\n", execTestPath, execTestQuery, parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 101 {
		select {
		case failure := <-targetError:
			t.Fatal(failure)
		default:
		}
		t.Fatalf("upgrade failed: %d", response.StatusCode)
	}
	_, _ = conn.Write([]byte("hello\n"))
	echo, err := reader.ReadString('\n')
	if err != nil || echo != "hello\n" {
		t.Fatalf("echo=%q %v", echo, err)
	}
	registry.Revoke(access.LeaseID)
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("revocation left upgraded transport open")
	}
}
func TestExecProxyBindingRejects(t *testing.T) {
	access := execAccessForTest("http://127.0.0.1:1")
	for _, query := range []string{
		strings.Replace(execTestQuery, "stdin=false", "stdin=true", 1), strings.Replace(execTestQuery, "tty=false", "tty=true", 1),
		strings.Replace(execTestQuery, "command=id", "command=sh", 1), execTestQuery + "&stdin=true", execTestQuery + "&token=secret",
	} {
		registry := NewStreamRegistry()
		h := ExecProxy{Authority: execAuthorityFunc(func(*http.Request) (ExecProxyAccess, error) { return access, nil }), Streams: registry}
		r := httptest.NewRequest("GET", execTestPath+"?"+query, nil)
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Connection", "Upgrade")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		registry.Close()
		if w.Code != 403 {
			t.Fatalf("binding accepted %q: %d", query, w.Code)
		}
	}
}

func TestExecProxyRejectsConsumedAdmissionBeforeDial(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("replayed exec reached target")
		w.WriteHeader(500)
	}))
	defer backend.Close()
	streams := NewStreamRegistry()
	defer streams.Close()
	access := execAccessForTest(backend.URL)
	access.Admit = func(context.Context) error { return ErrDispatchConflict }
	handler := ExecProxy{Authority: execAuthorityFunc(func(*http.Request) (ExecProxyAccess, error) { return access, nil }), Streams: streams}
	request := httptest.NewRequest("GET", execTestPath+"?"+execTestQuery, nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != 409 {
		t.Fatalf("replayed exec status=%d", result.Code)
	}
}

func TestExecProxyRequiresDispatchAdmission(t *testing.T) {
	access := execAccessForTest("http://127.0.0.1:1")
	access.Admit = nil
	streams := NewStreamRegistry()
	defer streams.Close()
	handler := ExecProxy{Authority: execAuthorityFunc(func(*http.Request) (ExecProxyAccess, error) { return access, nil }), Streams: streams}
	request := httptest.NewRequest("GET", execTestPath+"?"+execTestQuery, nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusForbidden {
		t.Fatalf("missing dispatch admission status=%d", result.Code)
	}
}

func TestExecProxyRejectsIncompleteUpgradeBeforeAuthorization(t *testing.T) {
	streams := NewStreamRegistry()
	defer streams.Close()
	handler := ExecProxy{Authority: execAuthorityFunc(func(*http.Request) (ExecProxyAccess, error) {
		t.Fatal("incomplete upgrade reached authorization")
		return ExecProxyAccess{}, nil
	}), Streams: streams}
	request := httptest.NewRequest("GET", execTestPath+"?"+execTestQuery, nil)
	request.Header.Set("Upgrade", "websocket")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusForbidden {
		t.Fatalf("incomplete upgrade status=%d", result.Code)
	}
}

func TestStreamReleaseKeepsRegistrationUntilTransportCloses(t *testing.T) {
	streams := NewStreamRegistry()
	defer streams.Close()
	const leaseID = "lease"
	registeredDuringClose := false
	release, err := streams.Register(leaseID, time.Now().Add(time.Minute), func() {
		streams.mu.Lock()
		defer streams.mu.Unlock()
		registeredDuringClose = len(streams.leases[leaseID].streams) == 1
	})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if !registeredDuringClose {
		t.Fatal("revocation could acknowledge while release was still closing the transport")
	}
}
