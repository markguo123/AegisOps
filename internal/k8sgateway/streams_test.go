package k8sgateway

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRevocationClosesActualTransport(t *testing.T) {
	registry := NewStreamRegistry()
	defer registry.Close()
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()
	release, err := registry.Register("transport", time.Now().Add(time.Minute), func() { _ = left.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	finished := make(chan error, 1)
	go func() { var b [1]byte; _, err := right.Read(b[:]); finished <- err }()
	registry.Revoke("transport")
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("revocation left transport open")
		}
	case <-time.After(time.Second):
		t.Fatal("transport did not terminate")
	}
}

func TestStreamRevocationDialRace(t *testing.T) {
	for range 100 {
		registry := NewStreamRegistry()
		var closed atomic.Int32
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			release, err := registry.Register("lease", time.Now().Add(time.Minute), func() { closed.Add(1) })
			if err == nil {
				release()
			} else if !errors.Is(err, ErrStreamLeaseRevoked) {
				t.Error(err)
			}
		}()
		go func() { defer wg.Done(); registry.Revoke("lease") }()
		wg.Wait()
		if closed.Load() != 1 {
			t.Fatal("transport was not closed exactly once")
		}
		if _, err := registry.Register("lease", time.Now().Add(time.Minute), func() {}); !errors.Is(err, ErrStreamLeaseRevoked) {
			t.Fatal("revocation lost")
		}
		registry.Close()
	}
}
func TestStreamExpiryAndShutdown(t *testing.T) {
	registry := NewStreamRegistry()
	defer registry.Close()
	closed := make(chan struct{})
	release, err := registry.Register("lease", time.Now().Add(30*time.Millisecond), func() { close(closed) })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("expiry did not close transport")
	}
	release()
	registry.Close()
	if _, err := registry.Register("next", time.Now().Add(time.Minute), func() {}); err == nil {
		t.Fatal("shutdown accepted stream")
	}
}
