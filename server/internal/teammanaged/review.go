package teammanaged

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"

	"github.com/multica-ai/multica/server/internal/teamfallback"
)

// Template contains only reviewed instructions and the actual candidate.
// Instance is opaque and personal. It does not expose the author, requester,
// source agent, provider configuration or a path on either host.
type Template struct {
	Instance     string           `json:"instance"`
	Version      int64            `json:"version"`
	Instructions string           `json:"instructions"`
	Candidate    teamfallback.Row `json:"candidate"`
}

func (c *ControllerClient) ReviewedTemplate(ctx context.Context) (Template, error) {
	if c == nil || c.session == nil || c.session.version <= 0 {
		return Template{}, errController
	}
	data, err := c.read(ctx, Frame{Op: "template"})
	if err != nil {
		return Template{}, err
	}
	return decodeTemplate(data, c.session.claim.Runtime, c.session.version)
}

func decodeTemplate(data []byte, runtime string, version int64) (Template, error) {
	var v Template
	if json.Unmarshal(data, &v) != nil || v.Version != version || v.Candidate.RuntimeID != runtime || len(v.Instance) != 64 {
		return Template{}, errController
	}
	if _, err := hex.DecodeString(v.Instance); err != nil {
		return Template{}, errController
	}
	if b, err := json.Marshal(v); err != nil || !bytes.Equal(b, data) {
		return Template{}, errController
	}
	return v, nil
}
