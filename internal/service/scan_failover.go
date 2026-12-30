package service

import (
	"context"
	"net/http"
	"net/url"
	"sync"

	"github.com/k8s-ai/k8s-ai/internal/store"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// scanFailover replaces a failed local Gateway channel at most once per scan.
// The replacement reopens the original durable lease and never retries mutations.
type scanFailover struct {
	mu          sync.Mutex
	open        func(context.Context) (*BoundRun, error)
	replacement *BoundRun
	endpoint    *url.URL
	transport   http.RoundTripper
	closed      bool
}

func (f *scanFailover) wrap(primary http.RoundTripper) http.RoundTripper {
	return scanRoundTripper{primary: primary, failover: f}
}

func (f *scanFailover) requestCount() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replacement == nil {
		return 0
	}
	return f.replacement.ScanRequestCount()
}

type scanRoundTripper struct {
	primary  http.RoundTripper
	failover *scanFailover
}

func (t scanRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	f := t.failover
	f.mu.Lock()
	transport, endpoint, closed := f.transport, f.endpoint, f.closed
	f.mu.Unlock()
	if closed {
		return nil, store.ErrScanLeaseDenied
	}
	if transport != nil {
		return scanRetry(r, transport, endpoint)
	}
	resp, err := t.primary.RoundTrip(r)
	if err == nil || resp != nil || !retryableScanRead(r) {
		return resp, err
	}
	transport, endpoint, replacementErr := f.resume(r.Context())
	if replacementErr != nil {
		return nil, replacementErr
	}
	return scanRetry(r, transport, endpoint)
}

func retryableScanRead(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.Body == nil || r.Body == http.NoBody) &&
		r.Header.Get("Upgrade") == "" && r.Context().Err() == nil
}

func scanRetry(r *http.Request, transport http.RoundTripper, endpoint *url.URL) (*http.Response, error) {
	if !retryableScanRead(r) {
		return nil, store.ErrScanLeaseDenied
	}
	request := r.Clone(r.Context())
	request.URL.Scheme, request.URL.Host = endpoint.Scheme, endpoint.Host
	request.Host = ""
	request.Header.Del("Authorization")
	return transport.RoundTrip(request)
}

func (f *scanFailover) resume(ctx context.Context) (http.RoundTripper, *url.URL, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, nil, store.ErrScanLeaseDenied
	}
	if f.transport != nil {
		return f.transport, f.endpoint, nil
	}
	run, err := f.open(ctx)
	if err != nil {
		return nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			run.closeScanTransport()
		}
	}()
	cfg, err := clientcmd.BuildConfigFromFlags("", run.Path)
	if err != nil {
		return nil, nil, err
	}
	endpoint, err := url.Parse(cfg.Host)
	if err != nil {
		return nil, nil, err
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, nil, err
	}
	f.replacement, f.endpoint, f.transport = run, endpoint, transport
	ok = true
	return transport, endpoint, nil
}

func (f *scanFailover) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.replacement != nil {
		f.replacement.closeScanTransport()
	}
}
