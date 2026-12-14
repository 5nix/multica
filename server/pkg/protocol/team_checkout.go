package protocol

// A blank URL lists the current choices for a private chat. A checkout
// requests exactly one repository, never the user's GitHub authorization.
type TaskCheckoutRequest struct {
	RuntimeID    string `json:"runtime_id"`
	DispatchedAt string `json:"dispatched_at"`
	ProjectID    string `json:"project_id,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
	Push         bool   `json:"push,omitempty"`
	URL          string `json:"url,omitempty"`
}

type TaskCheckoutResponse struct {
	URLs   []string `json:"urls,omitempty"`
	Branch string   `json:"branch,omitempty"`
	Token  string   `json:"token,omitempty"`
}
