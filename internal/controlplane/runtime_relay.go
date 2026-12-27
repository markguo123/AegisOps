package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/k8s-ai/k8s-ai/internal/controlapi"
)

func runtimeRelays(endpoints []string, client *http.Client) (func(context.Context, controlapi.RuntimeRelay), error) {
	if len(endpoints) == 0 {
		return nil, nil
	}
	if len(endpoints) > 16 {
		return nil, errors.New("too many API runtime relay endpoints")
	}
	var peers []string
	for _, raw := range endpoints {
		endpoint, err := url.Parse(raw)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil ||
			endpoint.RawQuery != "" || endpoint.Fragment != "" || endpoint.Path != "" && endpoint.Path != "/" {
			return nil, errors.New("invalid API runtime relay origin")
		}
		peers = append(peers, strings.TrimSuffix(endpoint.String(), "/")+"/internal/v1/runtime-stream/relay")
	}
	transport := *client
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return func(ctx context.Context, event controlapi.RuntimeRelay) {
		wire, err := json.Marshal(event)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		var pending sync.WaitGroup
		for _, peer := range peers {
			pending.Add(1)
			go func() {
				defer pending.Done()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer, bytes.NewReader(wire))
				if err != nil {
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Request-ID", event.RunID)
				resp, err := transport.Do(req)
				if err != nil {
					return
				}
				defer resp.Body.Close()
			}()
		}
		pending.Wait()
	}, nil
}
