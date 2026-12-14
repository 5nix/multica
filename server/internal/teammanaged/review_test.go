package teammanaged

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/teamfallback"
)

func TestReviewedProjection(t *testing.T) {
	c := machineClaim()
	value := Template{Instance: strings.Repeat("a", 64), Version: 2, Instructions: "reviewed", Candidate: teamfallback.Row{RuntimeID: c.Runtime, Model: "selected"}}
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeTemplate(b, c.Runtime, 2); err != nil || got != value {
		t.Fatal("lost reviewed projection")
	}
	if _, err := decodeTemplate(b, c.Runtime, 1); err == nil {
		t.Fatal("stale approval version")
	}
	if _, err := decodeTemplate(b, c.Task, 2); err == nil {
		t.Fatal("different runtime")
	}
	for _, bad := range []string{strings.Replace(string(b), "{", `{"owner":"other",`, 1), strings.Replace(string(b), "{", `{"version":1,`, 1), strings.Replace(string(b), value.Instance, "invalid", 1)} {
		if _, err := decodeTemplate([]byte(bad), c.Runtime, 2); err == nil {
			t.Fatal("unsafe projection")
		}
	}
}
