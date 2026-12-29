package session

// RuntimeChatInput is the persisted input shared by the Chat API, Runtime and
// execution proposal policy. Existing rows may omit History and DisabledTools.
type RuntimeChatInput struct {
	Mode                   Mode      `json:"mode"`
	Query                  string    `json:"query"`
	History                []Message `json:"history,omitempty"`
	Namespace              string    `json:"namespace,omitempty"`
	PodDiscoveryNamespaces []string  `json:"podDiscoveryNamespaces,omitempty"`
	DisabledTools          []string  `json:"disabledTools,omitempty"`
}
