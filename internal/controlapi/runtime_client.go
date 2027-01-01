package controlapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/k8s-ai/k8s-ai/internal/sse"
	"github.com/k8s-ai/k8s-ai/internal/store"
)

// RuntimeClient sends transient user-visible chunks and reads committed
// execution outputs using the Runtime's existing mTLS HTTP transport.
type RuntimeClient struct {
	Origin string
	HTTP   *http.Client
}

func (c RuntimeClient) PublishDelta(ctx context.Context, runID string, generation int64, seq uint64, delta sse.MessageDeltaData) error {
	if !token(runID) || generation <= 0 || seq == 0 {
		return errors.New("invalid runtime delta binding")
	}
	var payload runtimeDeltaInput
	payload.Generation, payload.Seq = generation, seq
	payload.Frame.Type, payload.Frame.Data = sse.EventMessageDelta, delta
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := c.request(ctx, http.MethodPost, "/internal/v1/runs/"+runID+"/stream", "", bytes.NewReader(raw), "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return errors.New("runtime delta not accepted")
	}
	return nil
}

func (c RuntimeClient) ReadExecutionOutput(ctx context.Context, runID, executionID string, generation int64) ([]byte, error) {
	if !token(runID) || !token(executionID) || generation <= 0 {
		return nil, errors.New("invalid runtime output binding")
	}
	resp, err := c.request(ctx, http.MethodGet, "/internal/v1/runs/"+runID+"/executions/"+executionID+"/output", "claimGeneration="+strconv.FormatInt(generation, 10), nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("execution output unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxExecutionOutput+1))
	if err != nil || len(data) > maxExecutionOutput {
		return nil, errors.New("execution output exceeds read limit")
	}
	return data, nil
}

// WriteChatCheckpoint commits a durable text anchor or batch using the same
// cursor and idempotency contract as the Runtime checkpoint endpoint.
func (c RuntimeClient) WriteChatCheckpoint(ctx context.Context, runID, commandID string, generation, expectedCursor int64, state json.RawMessage, text store.RuntimeChatText) (int64, error) {
	if !token(runID) || !token(commandID) || generation <= 0 || expectedCursor < 0 || !json.Valid(state) {
		return 0, errors.New("invalid chat checkpoint binding")
	}
	var legacy *store.RuntimeChatText
	if text.Message == nil && !text.NoMessage {
		legacy = &text
	}
	raw, err := json.Marshal(struct {
		Generation     int64                     `json:"claimGeneration"`
		ExpectedCursor int64                     `json:"expectedCursor"`
		Checkpoint     json.RawMessage           `json:"checkpoint"`
		Text           *store.RuntimeChatText    `json:"chatText,omitempty"`
		Message        *store.RuntimeChatMessage `json:"chatMessage,omitempty"`
	}{generation, expectedCursor, state, legacy, text.Message})
	if err != nil {
		return 0, err
	}
	resp, err := c.request(ctx, http.MethodPut, "/internal/v1/runs/"+runID+"/checkpoint", "", bytes.NewReader(raw), commandID)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("chat checkpoint not accepted (HTTP %d)", resp.StatusCode)
	}
	var envelope struct {
		Data struct {
			Cursor int64 `json:"cursor"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&envelope); err != nil || envelope.Data.Cursor != expectedCursor+1 {
		return 0, errors.New("invalid chat checkpoint receipt")
	}
	return envelope.Data.Cursor, nil
}

func (c RuntimeClient) request(ctx context.Context, method, path, query string, body io.Reader, key string) (*http.Response, error) {
	origin, err := url.Parse(c.Origin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil ||
		origin.RawQuery != "" || origin.Fragment != "" || origin.Path != "" && origin.Path != "/" || c.HTTP == nil {
		return nil, errors.New("invalid runtime control API origin")
	}
	origin.Path, origin.RawQuery = path, query
	req, err := http.NewRequestWithContext(ctx, method, origin.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Request-ID", rand.Text())
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client.Do(req)
}
