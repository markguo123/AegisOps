package gatewayresolver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/k8s-ai/k8s-ai/internal/executor"
	"github.com/k8s-ai/k8s-ai/internal/manifestx"
	"github.com/k8s-ai/k8s-ai/internal/model"
	"github.com/k8s-ai/k8s-ai/internal/operationplan"
)

func (r Resolver) prepareCreatePayload(target operationplan.Target, request *http.Request, inputs map[string]model.CreateSecretInput, execution string) ([]byte, error) {
	if target.Create == nil || request.Method == "GET" {
		return nil, nil
	}
	if request.Method != "POST" {
		return nil, ErrDenied
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, (256<<10)+1))
	request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(raw))
	request.ContentLength = int64(len(raw))
	request.GetBody = nil
	if err != nil || len(raw) > 256<<10 {
		return nil, ErrDenied
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil {
		return nil, ErrDenied
	}
	objects, _, err := target.Create.Parse(target.Namespace)
	if err != nil {
		return nil, ErrDenied
	}
	fingerprint := manifestx.Fingerprint(object)
	for _, candidate := range objects {
		if candidate.Fingerprint != fingerprint {
			continue
		}
		path := "/api/" + candidate.GVR.Version
		if candidate.GVR.Group != "" {
			path = "/apis/" + candidate.GVR.Group + "/" + candidate.GVR.Version
		}
		if candidate.Scope == manifestx.ScopeNamespaced {
			path += "/namespaces/" + candidate.Namespace
		}
		path += "/" + candidate.GVR.Resource
		if request.URL.Path != path {
			return nil, ErrDenied
		}
		if candidate.IsSecret() {
			values := map[string]string{}
			defer clear(values)
			for _, key := range candidate.SecretKeys {
				if !key.Ask || target.Prepare {
					continue
				}
				identity := candidate.Namespace + "/" + candidate.Name + "/" + key.Key
				input, ok := inputs[identity]
				if !ok || r.Cipher == nil || input.ExecutionID != execution {
					return nil, ErrDenied
				}
				plain, err := r.Cipher.Decrypt(input.Ciphertext)
				if err != nil {
					return nil, ErrDenied
				}
				var value struct {
					ExecutionID string `json:"executionId"`
					Identity    string `json:"identity"`
					Value       string `json:"value"`
				}
				err = json.Unmarshal(plain, &value)
				clear(plain)
				if err != nil || value.ExecutionID != execution || value.Identity != identity || value.Value == "" {
					return nil, ErrDenied
				}
				values[key.Key] = value.Value
			}
			body, _, err := executor.MaterializeSecretCreate(raw, target.Prepare, values)
			return body, err
		}
		return nil, nil
	}
	return nil, errors.New("creation content differs from approved manifest")
}

func createResponseProjector(response *http.Response) error {
	if response.Request == nil {
		return ErrDenied
	}
	path, _ := url.ParseRequestURI(response.Request.URL.RequestURI())
	if !strings.HasSuffix(path.Path, "/secrets") || response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	response.Body.Close()
	if err != nil || len(raw) > 1<<20 {
		return ErrDenied
	}
	var secret struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Name            string `json:"name"`
			Namespace       string `json:"namespace"`
			UID             string `json:"uid"`
			ResourceVersion string `json:"resourceVersion"`
			Generation      int64  `json:"generation,omitempty"`
		} `json:"metadata"`
		Type string                     `json:"type"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &secret) != nil || secret.Kind != "Secret" {
		return ErrDenied
	}
	for key := range secret.Data {
		secret.Data[key] = json.RawMessage(`""`)
	}
	safe, _ := json.Marshal(secret)
	response.Body = io.NopCloser(bytes.NewReader(safe))
	response.ContentLength = int64(len(safe))
	response.Header.Del("Content-Length")
	return nil
}
