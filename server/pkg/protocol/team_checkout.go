package protocol

// A blank URL lists the current choices for a private chat. A checkout
// requests exactly one repository, never the user's GitHub authorization.
type TaskCheckoutRequest struct {
	RuntimeID    string      `json:"runtime_id"`
	DispatchedAt string      `json:"dispatched_at"`
	ProjectID    string      `json:"project_id,omitempty"`
	ResourceID   string      `json:"resource_id,omitempty"`
	PublishMode  PublishMode `json:"publish_mode,omitempty"`
	Push         bool        `json:"push,omitempty"`
	URL          string      `json:"url,omitempty"`
}

type TaskCheckoutResponse struct {
	PublishMode PublishMode `json:"publish_mode,omitempty"`
	URLs        []string    `json:"urls,omitempty"`
	Branch      string      `json:"branch,omitempty"`
	Token       string      `json:"token,omitempty"`
}

// A project selects its normal publishing workflow and the maximum operations
// its tasks can request. An omitted operation from older clients means branch.
type PublishMode string

const (
	PublishLocal  PublishMode = "local"
	PublishBranch PublishMode = "branch"
	PublishPR     PublishMode = "pr"
	PublishMain   PublishMode = "main"
	PublishMerge  PublishMode = "merge"
)

func (m PublishMode) IsPolicy() bool {
	return m == PublishLocal || m == PublishBranch || m == PublishPR || m == PublishMain
}

func (m PublishMode) Allows(action PublishMode) bool {
	switch action {
	case "", PublishBranch:
		return m == PublishBranch || m == PublishPR || m == PublishMain
	case PublishPR:
		return m == PublishPR || m == PublishMain
	case PublishMain, PublishMerge:
		return m == PublishMain
	}
	return false
}

func (m PublishMode) NeedsPR() bool {
	return m == PublishPR || m == PublishMerge
}
