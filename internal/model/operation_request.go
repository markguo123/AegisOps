package model

type OperationRequest struct {
	Method      string `json:"method"`
	URI         string `json:"uri"`
	ContentType string `json:"contentType,omitempty"`
	Body        string `json:"body,omitempty"`
}
