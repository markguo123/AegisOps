package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type scanTestTransport func(*http.Request) (*http.Response, error)

func (f scanTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestScanFailoverDoesNotRetryAuthorizationDenials(t *testing.T) {
	var resumes int
	failover := &scanFailover{open: func(context.Context) (*BoundRun, error) {
		resumes++
		return nil, errors.New("unexpected retry")
	}}
	primary := scanTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
		}
		return nil, errors.New("connection failed")
	})
	transport := failover.wrap(primary)
	response, err := transport.RoundTrip(httptest.NewRequest(http.MethodGet, "https://gateway.test/api/v1/pods", nil))
	if err != nil || response == nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("authorization response changed: %v %v", response, err)
	}
	if _, err := transport.RoundTrip(httptest.NewRequest(http.MethodPost, "https://gateway.test/api/v1/pods", nil)); err == nil {
		t.Fatal("mutation connection failure was lost")
	}
	if resumes != 0 {
		t.Fatalf("opened %d replacement channels", resumes)
	}
}
